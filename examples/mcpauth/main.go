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

// Package main shows how to attach per-user Google Cloud credentials to an MCP
// toolset with the ADK auth subsystem, covering both the non-interactive path
// and the interactive (3-legged) OAuth consent flow.
//
// Run (needs a real streamable-HTTP MCP server and a GCP auth resource):
//
//	export GOOGLE_API_KEY=...           # for the Gemini model
//	export MCP_ENDPOINT=https://...     # streamable-HTTP MCP server URL
//	export GCP_AUTH_RESOURCE=projects/my-proj/locations/us/authProviders/my-provider
//	export GCP_CONTINUE_URI=https://my-app.example/oauth/callback   # 3-legged only
//	go run ./examples/mcpauth web
//
// The consent flow only completes against a real GCP resource; the code below is
// otherwise a faithful, buildable template for wiring auth into mcptoolset.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"

	"google.golang.org/genai"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/auth/gcp"
	"google.golang.org/adk/v2/cmd/launcher"
	"google.golang.org/adk/v2/cmd/launcher/full"
	"google.golang.org/adk/v2/model/gemini"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/mcptoolset"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	model, err := gemini.NewModel(ctx, "gemini-flash-latest", &genai.ClientConfig{
		APIKey: os.Getenv("GOOGLE_API_KEY"),
	})
	if err != nil {
		log.Fatalf("Failed to create model: %v", err)
	}

	endpoint := mustEnv("MCP_ENDPOINT")

	// gcp.NewProvider resolves a Google Cloud credential for the acting user. The
	// resource name selects the backing service automatically:
	//
	//	projects/*/locations/*/connectors/*     -> IAM Connector
	//	projects/*/locations/*/authProviders/*  -> Agent Identity (managed OAuth)
	//
	// The provider reads the user's identity from the ADK invocation context, so
	// each end user gets their own credential — never a single shared one.
	provider, err := gcp.NewProvider(gcp.Scheme{
		Name:   mustEnv("GCP_AUTH_RESOURCE"),
		Scopes: []string{"https://www.googleapis.com/auth/cloud-platform"},
		// ContinueURI is the developer-hosted landing that finalizes 3-legged
		// consent; leave empty for non-interactive (server-side) resources.
		ContinueURI: os.Getenv("GCP_CONTINUE_URI"),
	})
	if err != nil {
		log.Fatalf("Failed to create GCP auth provider: %v", err)
	}

	// Setting Config.Auth makes mcptoolset own transport construction: it builds
	// a streamable-HTTP transport to Endpoint whose client applies the resolved
	// credential to every request via a context-aware RoundTripper.
	mcpToolSet, err := mcptoolset.New(mcptoolset.Config{
		Endpoint: endpoint,
		Auth:     provider,
	})
	if err != nil {
		log.Fatalf("Failed to create MCP tool set: %v", err)
	}

	a, err := llmagent.New(llmagent.Config{
		Name:        "gcp_mcp_agent",
		Model:       model,
		Description: "Agent that calls an authenticated MCP server.",
		Instruction: "You are a helpful assistant. Use the available MCP tools to answer.",
		Toolsets:    []tool.Toolset{mcpToolSet},
	})
	if err != nil {
		log.Fatalf("Failed to create agent: %v", err)
	}

	// How auth resolves at run time:
	//
	//   - Non-interactive (server-side, 2-legged, ADC): the provider mints a
	//     credential and the transport attaches it. Nothing surfaces to the user.
	//
	//   - Interactive (3-legged): if the resource requires user consent, the tool
	//     pauses and ADK emits an "adk_request_credential" function call
	//     (see tool/authconsent) carrying the consent URL. The client — ADK Web,
	//     or the "web"/console launcher below — presents the URL; once the user
	//     consents, ADK resumes the original tool call automatically.
	config := &launcher.Config{
		AgentLoader: agent.NewSingleLoader(a),
	}
	l := full.NewLauncher()
	if err := l.Execute(ctx, config, os.Args[1:]); err != nil {
		log.Fatalf("Run failed: %v\n\n%s", err, l.CommandLineSyntax())
	}
}

func mustEnv(name string) string {
	v := os.Getenv(name)
	if v == "" {
		log.Fatalf("environment variable %s must be set", name)
	}
	return v
}
