// Copyright 2025 Google LLC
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

package gcsartifact

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/genai"

	"google.golang.org/adk/v2/artifact"
	"google.golang.org/adk/v2/internal/artifact/tests"
)

// newGCSArtifactServiceForTesting creates a gcsService for the specified bucket using a mocked inmemory client
func newGCSArtifactServiceForTesting(bucketName string) (artifact.Service, error) {
	client := newFakeClient()
	s := &gcsService{
		bucketName:    bucketName,
		storageClient: client,
		bucket:        client.bucket(bucketName),
	}
	return s, nil
}

func TestGCSArtifactService(t *testing.T) {
	factory := func(t *testing.T) (artifact.Service, error) {
		return newGCSArtifactServiceForTesting("new")
	}
	tests.TestArtifactService(t, "GCS", factory)
}

// TestGCSArtifactServiceConcurrentSave verifies that concurrent Save calls for
// the same artifact each receive a distinct version and none is clobbered.
//
// Without the does-not-exist precondition, two savers that list the same set of
// versions compute the same next version and the second write silently
// overwrites the first: duplicate returned versions and a lost object. With the
// precondition, the losing writer retries and gets the next free version, so N
// concurrent saves yield exactly versions 1..N.
func TestGCSArtifactServiceConcurrentSave(t *testing.T) {
	srv, err := newGCSArtifactServiceForTesting("concurrent")
	if err != nil {
		t.Fatalf("failed to set up service: %v", err)
	}

	const savers = 25
	req := func() *artifact.SaveRequest {
		return &artifact.SaveRequest{
			AppName: "app", UserID: "user", SessionID: "session", FileName: "file",
			Part: genai.NewPartFromBytes([]byte("data"), "text/plain"),
		}
	}

	var wg sync.WaitGroup
	gotVersions := make([]int64, savers)
	errs := make([]error, savers)
	for i := range savers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := srv.Save(t.Context(), req())
			if err != nil {
				errs[i] = err
				return
			}
			gotVersions[i] = resp.Version
		}()
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("saver %d: Save() failed: %v", i, err)
		}
	}

	slices.Sort(gotVersions)
	want := make([]int64, savers)
	for i := range want {
		want[i] = int64(i + 1)
	}
	if diff := cmp.Diff(want, gotVersions); diff != "" {
		t.Errorf("returned versions mismatch (-want +got):\n%s", diff)
	}

	// The stored versions must match what Save reported (nothing overwritten).
	resp, err := srv.Versions(t.Context(), &artifact.VersionsRequest{
		AppName: "app", UserID: "user", SessionID: "session", FileName: "file",
	})
	if err != nil {
		t.Fatalf("Versions() failed: %v", err)
	}
	stored := resp.Versions
	slices.Sort(stored)
	if diff := cmp.Diff(want, stored); diff != "" {
		t.Errorf("stored versions mismatch (-want +got):\n%s", diff)
	}
}

// ---------------------------------- Mock Implementations -----------------------------------
// fakeClient implements the gcsClient interface for testing.
type fakeClient struct {
	inMemoryBucket gcsBucket
}

func newFakeClient() gcsClient {
	return &fakeClient{
		inMemoryBucket: &fakeBucket{
			blobs: make(map[string]*fakeBlob),
		},
	}
}

// Bucket returns the singleton in-memory bucket.
func (c *fakeClient) bucket(name string) gcsBucket {
	return c.inMemoryBucket
}

// fakeBucket implements the gcsBucket interface for testing.
type fakeBucket struct {
	mu    sync.Mutex
	blobs map[string]*fakeBlob
}

// object returns a handle to the named blob, creating its (empty) backing store
// on first reference so that repeat handles to the same name share state.
func (f *fakeBucket) object(name string) gcsObject {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.blobs[name]
	if !ok {
		b = &fakeBlob{name: name}
		f.blobs[name] = b
	}
	return &fakeObject{blob: b}
}

// objects simulates iterating over the existing (written, not deleted) objects
// with a prefix.
func (f *fakeBucket) objects(ctx context.Context, q *storage.Query) gcsObjectIterator {
	f.mu.Lock()
	defer f.mu.Unlock()

	var matching []*fakeBlob
	for name, b := range f.blobs {
		if q != nil && q.Prefix != "" && !strings.HasPrefix(name, q.Prefix) {
			continue
		}
		if b.exists() {
			matching = append(matching, b)
		}
	}
	return &fakeObjectIterator{blobs: matching}
}

// fakeBlob is the in-memory backing store for a single object name. Handles
// (fakeObject) reference it by pointer so concurrent writers to the same name
// observe each other, which is what exercises the precondition path.
type fakeBlob struct {
	mu          sync.Mutex
	name        string
	data        []byte
	deleted     bool
	contentType string
}

// exists reports whether the blob currently holds data.
func (b *fakeBlob) exists() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.deleted && b.data != nil
}

// fakeObject implements the gcsObject interface for testing. It is a handle to a
// fakeBlob, optionally carrying a does-not-exist precondition (mirroring
// storage.ObjectHandle.If(Conditions{DoesNotExist: true})).
type fakeObject struct {
	blob         *fakeBlob
	mustNotExist bool
}

// newWriter returns a fake writer that commits data to the blob on Close.
func (o *fakeObject) newWriter(ctx context.Context) gcsWriter {
	return &fakeWriter{obj: o, buffer: &bytes.Buffer{}}
}

// ifNotExist returns a handle whose writes fail if the blob already exists.
func (o *fakeObject) ifNotExist() gcsObject {
	return &fakeObject{blob: o.blob, mustNotExist: true}
}

// attrs returns fake attributes for the object.
func (o *fakeObject) attrs(ctx context.Context) (*storage.ObjectAttrs, error) {
	b := o.blob
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.deleted || b.data == nil {
		return nil, storage.ErrObjectNotExist
	}
	return &storage.ObjectAttrs{Name: b.name, Created: time.Now(), ContentType: b.contentType}, nil
}

// delete marks the object as deleted in memory.
func (o *fakeObject) delete(ctx context.Context) error {
	b := o.blob
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deleted = true
	return nil
}

// newReader returns a reader for the in-memory data.
func (o *fakeObject) newReader(ctx context.Context) (io.ReadCloser, error) {
	b := o.blob
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.deleted || b.data == nil {
		return nil, fs.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(b.data)), nil
}

// fakeWriter is a helper type to simulate an *storage.Writer.
type fakeWriter struct {
	obj         *fakeObject
	buffer      *bytes.Buffer
	contentType string
}

func (w *fakeWriter) Write(p []byte) (n int, err error) {
	return w.buffer.Write(p)
}

// Close commits the buffered data. The precondition check and the commit happen
// under the blob lock so concurrent conditional writes are serialized the way
// GCS serializes them, and a violated precondition returns an HTTP 412 like GCS.
func (w *fakeWriter) Close() error {
	b := w.obj.blob
	b.mu.Lock()
	defer b.mu.Unlock()
	if w.obj.mustNotExist && !b.deleted && b.data != nil {
		return &googleapi.Error{Code: http.StatusPreconditionFailed, Message: "conditionNotMet"}
	}
	b.data = w.buffer.Bytes()
	b.contentType = w.contentType
	b.deleted = false
	return nil
}

// SetContentType implements the final piece of the interface.
func (w *fakeWriter) SetContentType(cType string) {
	w.contentType = cType
}

// fakeObjectIterator is a fake iterator that returns attributes from a slice.
type fakeObjectIterator struct {
	blobs []*fakeBlob
	index int
}

// next returns the next object in the slice or an iterator.Done error.
func (i *fakeObjectIterator) next() (*storage.ObjectAttrs, error) {
	if i.index >= len(i.blobs) {
		return nil, iterator.Done
	}
	b := i.blobs[i.index]
	i.index++
	b.mu.Lock()
	defer b.mu.Unlock()
	return &storage.ObjectAttrs{Name: b.name, ContentType: b.contentType}, nil
}

var (
	_ gcsClient         = (*fakeClient)(nil)
	_ gcsBucket         = (*fakeBucket)(nil)
	_ gcsObject         = (*fakeObject)(nil)
	_ gcsObjectIterator = (*fakeObjectIterator)(nil)
	_ gcsWriter         = (*fakeWriter)(nil)
)
