// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gcp

import (
	"context"
	"fmt"
	"sync"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/auth"
)

// Scheme identifies a GCP auth resource and the access it requests. It mirrors
// adk-python's GcpAuthProviderScheme.
type Scheme struct {
	// Name is the full resource name, routed by [Client]: either
	// projects/*/locations/*/connectors/* (IAM Connector) or
	// projects/*/locations/*/authProviders/* (Agent Identity).
	Name string
	// Scopes are the OAuth scopes requested for the credential.
	Scopes []string
	// ContinueURI is the developer-hosted URI used to finalize managed-OAuth
	// (3-legged) flows; unused by non-interactive flows.
	ContinueURI string
}

// ProviderConfig configures a provider built by [NewProvider]. A nil
// *ProviderConfig, or any zero-valued field, uses the corresponding default.
type ProviderConfig struct {
	// Client reaches the credential services. When nil, a default client (backed
	// by Application Default Credentials) is created lazily on first use.
	Client *Client
	// Store caches resolved credentials across requests (keyed by app, user, and
	// resource). When nil, an in-memory store is used. Caching matters here
	// because each miss is a network round-trip (and up to a ~10s pending poll)
	// to the credential service.
	Store auth.CredentialStore
}

// NewProvider returns an [auth.CredentialProvider] that resolves credentials for
// the given GCP resource via the Agent Identity / IAM Connector services.
//
// The acting user is taken from the ADK context ([agent.FromContext]) at resolve
// time, so the provider must run within an agent invocation (e.g. wired into
// mcptoolset or remoteagent).
func NewProvider(scheme Scheme, cfg *ProviderConfig) (auth.CredentialProvider, error) {
	if scheme.Name == "" {
		return nil, fmt.Errorf("gcp: NewProvider requires a scheme Name")
	}
	if cfg == nil {
		cfg = &ProviderConfig{}
	}
	store := cfg.Store
	if store == nil {
		store = auth.NewInMemoryCredentialStore()
	}
	return &provider{scheme: scheme, store: store, client: cfg.Client}, nil
}

type provider struct {
	scheme Scheme
	store  auth.CredentialStore

	mu     sync.Mutex
	client *Client
}

var _ auth.CredentialProvider = (*provider)(nil)

// Credential implements [auth.CredentialProvider].
func (p *provider) Credential(ctx context.Context) (auth.Credential, error) {
	rc, err := agent.RequireContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("gcp: %w", err)
	}
	userID := rc.UserID()
	if userID == "" {
		return nil, fmt.Errorf("gcp: ADK context has no user id")
	}

	key := auth.CredentialKey{AppName: rc.AppName(), UserID: userID, Key: p.scheme.Name}
	if cred, ok, err := p.store.Get(ctx, key); err == nil && ok {
		return cred, nil
	}

	client, err := p.resolveClient(ctx)
	if err != nil {
		return nil, err
	}
	cred, expiresAt, err := client.retrieve(ctx, Request{
		Resource:    p.scheme.Name,
		UserID:      userID,
		Scopes:      p.scheme.Scopes,
		ContinueURI: p.scheme.ContinueURI,
	})
	if err != nil {
		return nil, err
	}
	// Best-effort cache: a store write failure must not fail auth.
	_ = p.store.Set(ctx, key, cred, expiresAt)
	return cred, nil
}

// resolveClient returns the configured client, creating a default one (backed by
// Application Default Credentials) on first use. The client's lifetime is
// detached from this one request with [context.WithoutCancel] (it is cached and
// reused) while keeping ctx's values.
func (p *provider) resolveClient(ctx context.Context) (*Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client == nil {
		c, err := NewClient(context.WithoutCancel(ctx), nil)
		if err != nil {
			return nil, err
		}
		p.client = c
	}
	return p.client, nil
}
