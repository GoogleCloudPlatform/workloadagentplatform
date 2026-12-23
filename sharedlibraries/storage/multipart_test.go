/*
Copyright 2024 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"golang.org/x/oauth2/google"
	"golang.org/x/oauth2"
)

const (
	defaultObjectName = "object.txt"
	fakeUploadID      = "fake-upload-id"

	xmlResponseBodyTemplate = `<?xml version="1.0" encoding="UTF-8"?>
	<ListPartsResult>
		<Bucket>test-bucket</Bucket>
		<Key>object.txt</Key>
		<UploadId>fake-upload-id</UploadId>
	</ListPartsResult>
	`
)

var (
	gcsURLPrefix               = fmt.Sprintf("https://%s.storage.googleapis.com/%s", defaultBucketName, defaultObjectName)
	initMultipartUploadURL     = gcsURLPrefix + "?uploads"
	completeMultipartUploadURL = gcsURLPrefix + fmt.Sprintf("?uploadId=%s", fakeUploadID)
	uploadPartURLPrefix        = gcsURLPrefix + fmt.Sprintf("?uploadId=%s&partNumber=", fakeUploadID)
	partNumberExtracter        = regexp.MustCompile("partNumber=([0-9]+)")

	defaultTokenGetter = func(context.Context, ...string) (oauth2.TokenSource, error) {
		return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "fake-token"}), nil
	}
	defaultToken = &oauth2.Token{AccessToken: "fake-token"}

	defaultReadWriter = ReadWriter{
		BucketHandle:           defaultBucketHandle,
		BucketName:             defaultBucketName,
		ObjectName:             defaultObjectName,
		Metadata:               map[string]string{"X-Backup-Type": "FILE"},
		StorageClass:           "STANDARD",
		ChunkSizeMb:            DefaultChunkSizeMb,
		XMLMultipartUpload:     true,
		XMLMultipartWorkers:    16,
		MaxRetries:             3,
		RetryBackoffInitial:    time.Millisecond,
		RetryBackoffMax:        time.Millisecond,
		RetryBackoffMultiplier: 2,
	}

	defaultMultipartWriter = func(newClient HTTPClient, partNum int64) *MultipartWriter {
		uploadCtx, cancelUpload := context.WithCancel(context.Background())
		w := &MultipartWriter{
			bucket:                 defaultBucketHandle,
			objectName:             defaultObjectName,
			fileType:               "FILE",
			tokenSource:            oauth2.StaticTokenSource(defaultToken),
			httpClient:             newClient(time.Millisecond, defaultTransport()),
			ctx:                    context.Background(),
			uploadCtx:              uploadCtx,
			cancelUpload:           cancelUpload,
			baseURL:                fmt.Sprintf("https://%s.storage.googleapis.com/%s", defaultBucketName, defaultObjectName),
			partSizeBytes:          DefaultChunkSizeMb,
			partNum:                partNum,
			maxRetries:             3,
			retryBackoffInitial:    time.Millisecond,
			retryBackoffMax:        time.Millisecond,
			retryBackoffMultiplier: 2,
			mu:                     &sync.Mutex{},
			parts:                  make(map[int64]objectPart),
			workers:                make([]*uploadWorker, 4),
			idleWorkers:            make(chan *uploadWorker, 4),
			uploadID:               fakeUploadID,
		}
		for i := 0; i < len(w.workers); i++ {
			w.workers[i] = &uploadWorker{
				w:          w,
				httpClient: newClient(time.Millisecond, defaultTransport()),
				buffer:     make([]byte, w.partSizeBytes),
			}
			w.idleWorkers <- w.workers[i]
		}
		return w
	}

	httpClientError = func(timeout time.Duration, trans *http.Transport) httpClient {
		return &mockHTTPClient{
			do: func(r *http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("error")
			},
		}
	}
	httpClientServerError = func(timeout time.Duration, trans *http.Transport) httpClient {
		return &mockHTTPClient{
			do: func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					Status:     "500",
					StatusCode: http.StatusInternalServerError,
					Body:       io.NopCloser(strings.NewReader("internal server error")),
				}, nil
			},
		}
	}
	httpClientSuccess = func(timeout time.Duration, trans *http.Transport) httpClient {
		return &mockHTTPClient{
			do: func(r *http.Request) (*http.Response, error) {
				if r.URL.String() == initMultipartUploadURL {
					return &http.Response{
						Status:     "OK",
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(xmlResponseBodyTemplate)),
					}, nil
				}

				if r.URL.String() == completeMultipartUploadURL {
					return &http.Response{
						Status:     "OK",
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(xmlResponseBodyTemplate)),
					}, nil
				}

				partNumberStr := partNumberExtracter.FindStringSubmatch(r.URL.String())[1]
				return &http.Response{
					Status:     "OK",
					StatusCode: http.StatusOK,
					Header:     http.Header{"Etag": []string{partNumberStr}},
				}, nil
			},
		}
	}
	httpClientEmptyResponse = func(timeout time.Duration, trans *http.Transport) httpClient {
		return &mockHTTPClient{
			do: func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					Status:     "OK",
					StatusCode: http.StatusOK,
				}, nil
			},
		}
	}
)

func httpClientVerify(url string, headers map[string]string) HTTPClient {
	return func(timeout time.Duration, trans *http.Transport) httpClient {
		return &mockHTTPClient{
			do: func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != url {
					return nil, fmt.Errorf("request.URL.String() = %v, want: %v", r.URL.String(), url)
				}
				for k, v := range headers {
					if r.Header.Get(k) != v {
						return nil, fmt.Errorf("request.Header.Get(%v) = %v, want: %v", k, r.Header.Get(k), v)
					}
				}

				return &http.Response{
					Status:     "OK",
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(xmlResponseBodyTemplate)),
				}, nil
			},
		}
	}
}

type mockAuthToken struct {
	token string
}

func (t *mockAuthToken) SetAuthHeader(r *http.Request) {
	r.Header.Set("Authorization", t.token)
}

type mockHTTPClient struct {
	do func(*http.Request) (*http.Response, error)
}

func (c *mockHTTPClient) Do(req *http.Request) (*http.Response, error) {
	return c.do(req)
}

func createRespBody(text string) io.ReadCloser {
	return io.NopCloser(strings.NewReader(text))
}

func TestNewMultipartWriter(t *testing.T) {
	tests := []struct {
		name         string
		rw           ReadWriter
		newClient    HTTPClient
		tokenGetter  DefaultTokenGetter
		jsonCred     JSONCredentialsGetter
		wantUploadID string
		wantErr      error
	}{
		{
			name: "TokenFetchFailureDefault",
			rw:   defaultReadWriter,
			tokenGetter: func(context.Context, ...string) (oauth2.TokenSource, error) {
				return nil, fmt.Errorf("token fetch failure")
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name: "TokenFetchFailureServiceAccount",
			rw:   ReadWriter{XMLMultipartServiceAccount: "fake-service-account"},
			jsonCred: func(context.Context, []byte, ...string) (*google.Credentials, error) {
				return nil, fmt.Errorf("token fetch failure")
			},
			wantErr: cmpopts.AnyError,
		},
		{
			name:        "InitMultipartUploadFailure",
			rw:          defaultReadWriter,
			tokenGetter: defaultTokenGetter,
			newClient:   httpClientError,
			wantErr:     cmpopts.AnyError,
		},
		{
			name:        "CheckResponseFailure",
			rw:          defaultReadWriter,
			tokenGetter: defaultTokenGetter,
			newClient:   httpClientServerError,
			wantErr:     cmpopts.AnyError,
		},
		{
			name:        "InitMultipartUploadSuccess",
			rw:          defaultReadWriter,
			tokenGetter: defaultTokenGetter,
			newClient: httpClientVerify(initMultipartUploadURL, map[string]string{
				"Content-Length": "0",
				"Content-Type":   "application/octet-stream",
				"Authorization":  "Bearer fake-token",
			}),
			wantUploadID: fakeUploadID,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, gotErr := test.rw.NewMultipartWriter(context.Background(), test.newClient, test.tokenGetter, test.jsonCred)
			if got != nil && got.uploadID != test.wantUploadID {
				t.Errorf("NewMultipartWriter() = %v, want %v", got.uploadID, test.wantUploadID)
			}
			if !cmp.Equal(gotErr, test.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("NewMultipartWriter() = %v, want %v", gotErr, test.wantErr)
			}
		})
	}
}

func TestWrite(t *testing.T) {
	tests := []struct {
		name          string
		w             *MultipartWriter
		p             []byte
		wantBytes     int
		wantUploadErr error
	}{
		{
			name:      "WriteLessThanPartSizeSuccess",
			w:         defaultMultipartWriter(httpClientSuccess, 1),
			p:         []byte("123456789"),
			wantBytes: 9,
		},
		{
			name:      "WriteMoreThanPartSizeSuccess",
			w:         defaultMultipartWriter(httpClientSuccess, 1),
			p:         []byte("123456789123456789"),
			wantBytes: 18,
		},
		{
			name:          "WriteFailureRequestError",
			w:             defaultMultipartWriter(httpClientError, 1),
			p:             []byte("123456789123456789"),
			wantBytes:     18,
			wantUploadErr: cmpopts.AnyError,
		},
		{
			name:          "WriteFailureBadResponse",
			w:             defaultMultipartWriter(httpClientServerError, 1),
			p:             []byte("123456789123456789"),
			wantBytes:     18,
			wantUploadErr: cmpopts.AnyError,
		},
		{
			name:          "WriteFailureNoETag",
			w:             defaultMultipartWriter(httpClientEmptyResponse, 1),
			p:             []byte("123456789123456789"),
			wantBytes:     18,
			wantUploadErr: cmpopts.AnyError,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.w.cancelUpload != nil {
				defer test.w.cancelUpload()
			}
			gotBytes, gotErr := test.w.Write(test.p)
			// Wait for all workers to finish.
			if test.w.currentWorker != nil {
				go test.w.currentWorker.uploadPartAsync(test.w.partNum)
			}
			for i := 0; i < len(test.w.workers); i++ {
				<-test.w.idleWorkers
			}

			if gotBytes != test.wantBytes {
				t.Errorf("Write() = %v, want %v", gotBytes, test.wantBytes)
			}
			if gotErr != nil {
				t.Errorf("Write() = %v, want <nil>", gotErr)
			}
			if !cmp.Equal(test.w.uploadErr, test.wantUploadErr, cmpopts.EquateErrors()) {
				t.Errorf("Write() uploadErr = %v, want %v", test.w.uploadErr, test.wantUploadErr)
			}
		})
	}
}

func TestClose(t *testing.T) {
	tests := []struct {
		name    string
		w       *MultipartWriter
		p       []byte
		wantErr error
	}{
		{
			name: "EmptyDataSuccess",
			w:    defaultMultipartWriter(httpClientSuccess, 1),
		},
		{
			name:    "CloseRequestError",
			w:       defaultMultipartWriter(httpClientError, 1),
			wantErr: cmpopts.AnyError,
		},
		{
			name:    "CloseRequestBadResponse",
			w:       defaultMultipartWriter(httpClientServerError, 1),
			wantErr: cmpopts.AnyError,
		},
		{
			name:    "ErrorOnLastWrite",
			w:       defaultMultipartWriter(httpClientServerError, 1),
			p:       []byte("12345"),
			wantErr: cmpopts.AnyError,
		},
		{
			name:    "PartNumFailure",
			w:       defaultMultipartWriter(httpClientSuccess, 2),
			p:       []byte("12345"),
			wantErr: cmpopts.AnyError,
		},
		{
			name: "WriteAndCloseSuccess",
			w:    defaultMultipartWriter(httpClientSuccess, 1),
			p:    []byte("12345"),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.w.Write(test.p)
			gotErr := test.w.Close()
			if !cmp.Equal(gotErr, test.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("Close() = %v, want %v", gotErr, test.wantErr)
			}
		})
	}
}

func TestNewMultipartWriterUniverseDomain(t *testing.T) {
	tests := []struct {
		name     string
		env      string
		endpoint string
		wantURL  string
	}{
		{
			name:    "defaultUniverse",
			env:     "",
			wantURL: fmt.Sprintf("https://%s.storage.googleapis.com/%s?uploads", defaultBucketName, defaultObjectName),
		},
		{
			name:    "tpcUniverse",
			env:     "apis-berlin-build0.goog",
			wantURL: fmt.Sprintf("https://%s.storage.apis-berlin-build0.goog/%s?uploads", defaultBucketName, defaultObjectName),
		},
		{
			name:     "configuredEndpointOverridesUniverse",
			env:      "apis-berlin-build0.goog",
			endpoint: "custom.endpoint.com",
			wantURL:  fmt.Sprintf("https://%s.custom.endpoint.com/%s?uploads", defaultBucketName, defaultObjectName),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", test.env)
			rw := defaultReadWriter
			rw.XMLMultipartEndpoint = test.endpoint

			got, err := rw.NewMultipartWriter(t.Context(), httpClientVerify(test.wantURL, nil), defaultTokenGetter, nil)
			if err != nil {
				t.Fatalf("NewMultipartWriter() returned unexpected error: %v", err)
			}
			if got.uploadID != fakeUploadID {
				t.Errorf("NewMultipartWriter() uploadID = %q, want %q", got.uploadID, fakeUploadID)
			}
		})
	}
}

type fakeMultipartServer struct {
	mu            sync.Mutex
	authHeaders   []string
	partHeaders   []string
	deleteAuth    string
	initCount     atomic.Int32
	completeCount atomic.Int32
	deleteCount   atomic.Int32
	inFlight      atomic.Int32
	onPart        func(r *http.Request) (*http.Response, error)
}

func (f *fakeMultipartServer) clientFactory() HTTPClient {
	return func(timeout time.Duration, trans *http.Transport) httpClient {
		return &mockHTTPClient{
			do: func(r *http.Request) (*http.Response, error) {
				auth := r.Header.Get("Authorization")
				switch {
				case r.Method == http.MethodPost && r.URL.String() == initMultipartUploadURL:
					f.initCount.Add(1)
					f.mu.Lock()
					f.authHeaders = append(f.authHeaders, auth)
					f.mu.Unlock()
					return &http.Response{
						Status:     "OK",
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(xmlResponseBodyTemplate)),
					}, nil
				case r.Method == http.MethodPost && r.URL.String() == completeMultipartUploadURL:
					f.completeCount.Add(1)
					f.mu.Lock()
					f.authHeaders = append(f.authHeaders, auth)
					f.mu.Unlock()
					return &http.Response{
						Status:     "OK",
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(xmlResponseBodyTemplate)),
					}, nil
				case r.Method == http.MethodDelete && r.URL.String() == completeMultipartUploadURL:
					f.deleteCount.Add(1)
					f.mu.Lock()
					f.deleteAuth = auth
					f.mu.Unlock()
					return &http.Response{Status: "204 No Content", StatusCode: http.StatusNoContent}, nil
				default:
					f.inFlight.Add(1)
					defer f.inFlight.Add(-1)
					f.mu.Lock()
					f.authHeaders = append(f.authHeaders, auth)
					f.partHeaders = append(f.partHeaders, auth)
					f.mu.Unlock()
					if f.onPart != nil {
						return f.onPart(r)
					}
					partNumberStr := partNumberExtracter.FindStringSubmatch(r.URL.String())[1]
					return &http.Response{
						Status:     "OK",
						StatusCode: http.StatusOK,
						Header:     http.Header{"Etag": []string{partNumberStr}},
					}, nil
				}
			},
		}
	}
}

func (f *fakeMultipartServer) serverErrorPart(*http.Request) (*http.Response, error) {
	return &http.Response{
		Status:     "500 Internal Server Error",
		StatusCode: http.StatusInternalServerError,
		Body:       io.NopCloser(strings.NewReader("server failure")),
	}, nil
}

type testMultipartWriterOptions struct {
	tokenGetter   DefaultTokenGetter
	jsonCreds     JSONCredentialsGetter
	partSizeBytes int64
}

func newTestMultipartWriter(ctx context.Context, t *testing.T, rw ReadWriter, srv *fakeMultipartServer, opts testMultipartWriterOptions) *MultipartWriter {
	t.Helper()
	tokenGetter := opts.tokenGetter
	if tokenGetter == nil && opts.jsonCreds == nil {
		tokenGetter = defaultTokenGetter
	}
	w, err := rw.NewMultipartWriter(ctx, srv.clientFactory(), tokenGetter, opts.jsonCreds)
	if err != nil {
		t.Fatalf("NewMultipartWriter() unexpected error: %v", err)
	}
	if opts.partSizeBytes > 0 {
		w.partSizeBytes = opts.partSizeBytes
		for _, worker := range w.workers {
			worker.buffer = make([]byte, opts.partSizeBytes)
		}
	}
	return w
}

type sequenceTokenSource struct {
	mu     sync.Mutex
	tokens []*oauth2.Token
	errs   []error
	calls  int
}

func (s *sequenceTokenSource) Token() (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.calls
	s.calls++
	if idx < len(s.errs) && s.errs[idx] != nil {
		return nil, s.errs[idx]
	}
	if len(s.tokens) == 0 {
		return nil, errors.New("no tokens configured")
	}
	if idx >= len(s.tokens) {
		idx = len(s.tokens) - 1
	}
	return s.tokens[idx], nil
}

func (s *sequenceTokenSource) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type ctxAwareTokenSource struct {
	ctx   context.Context
	inner oauth2.TokenSource
}

func (c *ctxAwareTokenSource) Token() (*oauth2.Token, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	return c.inner.Token()
}

func TestMultipartWriterTokenRefreshAcrossParts(t *testing.T) {
	expired := time.Now().Add(-time.Second)
	valid := time.Now().Add(time.Hour)
	ts := &sequenceTokenSource{
		tokens: []*oauth2.Token{
			{AccessToken: "validation-token", Expiry: expired},
			{AccessToken: "init-token", Expiry: expired},
			{AccessToken: "part1-token", Expiry: expired},
			{AccessToken: "refreshed-token", Expiry: valid},
		},
	}

	srv := &fakeMultipartServer{}
	rw := defaultReadWriter
	rw.XMLMultipartWorkers = 1
	rw.ChunkSizeMb = 1
	w := newTestMultipartWriter(t.Context(), t, rw, srv, testMultipartWriterOptions{
		tokenGetter: func(context.Context, ...string) (oauth2.TokenSource, error) {
			return ts, nil
		},
		partSizeBytes: 4,
	})

	if _, err := w.Write([]byte("AAAABBBBCCCC")); err != nil {
		t.Fatalf("Write() unexpected error: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close() unexpected error: %v", err)
	}

	wantAuthHeaders := []string{
		"Bearer init-token",
		"Bearer part1-token",
		"Bearer refreshed-token",
		"Bearer refreshed-token",
		"Bearer refreshed-token",
	}
	if diff := cmp.Diff(wantAuthHeaders, srv.authHeaders); diff != "" {
		t.Errorf("Authorization headers across init/parts/complete diff (-want +got):\n%s", diff)
	}
	// Expect 4 Token() calls total: validation, init, part1, and part2 (cached for part3 and complete).
	if gotCalls, wantCalls := ts.callCount(), 4; gotCalls != wantCalls {
		t.Errorf("TokenSource.Token() call count = %d, want %d", gotCalls, wantCalls)
	}
}

func TestMultipartWriterTokenRefreshOnPartRetry(t *testing.T) {
	expired := time.Now().Add(-time.Second)
	valid := time.Now().Add(time.Hour)
	ts := &sequenceTokenSource{
		tokens: []*oauth2.Token{
			{AccessToken: "validation-token", Expiry: expired},
			{AccessToken: "init-token", Expiry: expired},
			{AccessToken: "expired-part-token", Expiry: expired},
			{AccessToken: "fresh-retry-token", Expiry: valid},
		},
	}
	var partAttempts atomic.Int32
	srv := &fakeMultipartServer{
		onPart: func(r *http.Request) (*http.Response, error) {
			if partAttempts.Add(1) == 1 {
				return &http.Response{
					Status:     "401 Unauthorized",
					StatusCode: http.StatusUnauthorized,
					Body:       io.NopCloser(strings.NewReader("expired token")),
				}, nil
			}
			partNumberStr := partNumberExtracter.FindStringSubmatch(r.URL.String())[1]
			return &http.Response{
				Status:     "OK",
				StatusCode: http.StatusOK,
				Header:     http.Header{"Etag": []string{partNumberStr}},
			}, nil
		},
	}

	rw := defaultReadWriter
	rw.XMLMultipartWorkers = 1
	rw.ChunkSizeMb = 1
	w := newTestMultipartWriter(t.Context(), t, rw, srv, testMultipartWriterOptions{
		tokenGetter: func(context.Context, ...string) (oauth2.TokenSource, error) {
			return ts, nil
		},
		partSizeBytes: 4,
	})

	if _, err := w.Write([]byte("AAAA")); err != nil {
		t.Fatalf("Write() unexpected error: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close() unexpected error: %v", err)
	}
	wantHeaders := []string{"Bearer expired-part-token", "Bearer fresh-retry-token"}
	if diff := cmp.Diff(wantHeaders, srv.partHeaders); diff != "" {
		t.Errorf("part retry Authorization headers diff (-want +got):\n%s", diff)
	}
}

func TestMultipartWriterTokenRefreshOnAbort(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	expired := time.Now().Add(-time.Second)
	valid := time.Now().Add(time.Hour)
	ts := &sequenceTokenSource{
		tokens: []*oauth2.Token{
			{AccessToken: "validation-token", Expiry: expired},
			{AccessToken: "init-token", Expiry: expired},
			{AccessToken: "abort-token", Expiry: valid},
		},
	}
	srv := &fakeMultipartServer{}
	rw := defaultReadWriter
	rw.XMLMultipartWorkers = 1
	rw.ChunkSizeMb = 1
	w := newTestMultipartWriter(ctx, t, rw, srv, testMultipartWriterOptions{
		tokenGetter: func(tsCtx context.Context, _ ...string) (oauth2.TokenSource, error) {
			return &ctxAwareTokenSource{ctx: tsCtx, inner: ts}, nil
		},
	})
	// Cancel parent context while cached token is expired; Abort() must still
	// refresh the token and send DELETE once.
	cancel()

	if err := w.Abort(); err != nil {
		t.Fatalf("first Abort() unexpected error: %v", err)
	}
	if err := w.Abort(); err != nil {
		t.Fatalf("second Abort() unexpected error: %v", err)
	}
	if srv.deleteAuth != "Bearer abort-token" {
		t.Errorf("DELETE Authorization header = %q, want %q", srv.deleteAuth, "Bearer abort-token")
	}
	if got := srv.deleteCount.Load(); got != 1 {
		t.Errorf("DELETE request count after repeated Abort() = %d, want 1", got)
	}
}

func TestMultipartWriterTokenRefreshFailure(t *testing.T) {
	expired := time.Now().Add(-time.Second)
	ts := &sequenceTokenSource{
		tokens: []*oauth2.Token{
			{AccessToken: "validation-token", Expiry: expired},
			{AccessToken: "init-token", Expiry: expired},
		},
		errs: []error{nil, nil, errors.New("token refresh unavailable")},
	}

	srv := &fakeMultipartServer{}
	rw := defaultReadWriter
	rw.XMLMultipartWorkers = 1
	rw.ChunkSizeMb = 1
	rw.MaxRetries = 0
	w := newTestMultipartWriter(t.Context(), t, rw, srv, testMultipartWriterOptions{
		tokenGetter: func(context.Context, ...string) (oauth2.TokenSource, error) {
			return ts, nil
		},
		partSizeBytes: 4,
	})

	if _, err := w.Write([]byte("AAAA")); err != nil {
		t.Fatalf("Write() unexpected error: %v", err)
	}
	if err := w.Close(); err == nil {
		t.Error("Close() after token refresh failure = nil, want error")
	}
}

func TestNewMultipartWriterServiceAccountRefresh(t *testing.T) {
	saPath := filepath.Join(t.TempDir(), "sa.json")
	if err := os.WriteFile(saPath, []byte(`{"type":"service_account"}`), 0o600); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", saPath, err)
	}

	expired := time.Now().Add(-time.Second)
	valid := time.Now().Add(time.Hour)
	ts := &sequenceTokenSource{
		tokens: []*oauth2.Token{
			{AccessToken: "sa-validation-token", Expiry: expired},
			{AccessToken: "sa-init-token", Expiry: expired},
			{AccessToken: "sa-part-token", Expiry: valid},
		},
	}

	srv := &fakeMultipartServer{}
	rw := defaultReadWriter
	rw.XMLMultipartServiceAccount = saPath
	rw.XMLMultipartWorkers = 1
	rw.ChunkSizeMb = 1
	w := newTestMultipartWriter(t.Context(), t, rw, srv, testMultipartWriterOptions{
		jsonCreds: func(context.Context, []byte, ...string) (*google.Credentials, error) {
			return &google.Credentials{TokenSource: ts}, nil
		},
		partSizeBytes: 4,
	})

	if _, err := w.Write([]byte("AAAA")); err != nil {
		t.Fatalf("Write() unexpected error: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close() unexpected error: %v", err)
	}

	wantHeaders := []string{"Bearer sa-init-token", "Bearer sa-part-token", "Bearer sa-part-token"}
	if diff := cmp.Diff(wantHeaders, srv.authHeaders); diff != "" {
		t.Errorf("service account Authorization headers diff (-want +got):\n%s", diff)
	}
}

func TestMultipartWriterConcurrentUploadErrRaceAndAbort(t *testing.T) {
	srv := &fakeMultipartServer{}
	srv.onPart = srv.serverErrorPart

	rw := defaultReadWriter
	rw.XMLMultipartWorkers = 4
	rw.ChunkSizeMb = 1
	rw.MaxRetries = 1
	w := newTestMultipartWriter(t.Context(), t, rw, srv, testMultipartWriterOptions{partSizeBytes: 8})

	var writeErr error
	chunk := []byte("12345678")
	for i := 0; i < 32; i++ {
		if _, err := w.Write(chunk); err != nil {
			writeErr = err
			break
		}
	}
	if writeErr == nil {
		writeErr = w.Close()
	}
	if writeErr == nil {
		t.Fatal("Write()/Close() with failing server = nil, want error")
	}
	if got := srv.inFlight.Load(); got != 0 {
		t.Errorf("in-flight workers after failure return = %d, want 0", got)
	}
	if got := srv.deleteCount.Load(); got != 1 {
		t.Errorf("DELETE abort count = %d, want 1", got)
	}
}

func TestMultipartWriterAbortCancelsBackoff(t *testing.T) {
	firstAttempt := make(chan struct{})
	var once sync.Once
	srv := &fakeMultipartServer{}
	srv.onPart = func(r *http.Request) (*http.Response, error) {
		once.Do(func() { close(firstAttempt) })
		return srv.serverErrorPart(r)
	}

	rw := defaultReadWriter
	rw.XMLMultipartWorkers = 1
	rw.ChunkSizeMb = 1
	rw.MaxRetries = 5
	rw.RetryBackoffInitial = time.Minute
	rw.RetryBackoffMax = time.Minute
	w := newTestMultipartWriter(t.Context(), t, rw, srv, testMultipartWriterOptions{partSizeBytes: 4})

	if _, err := w.Write([]byte("AAAA")); err != nil {
		t.Fatalf("Write() unexpected error: %v", err)
	}
	<-firstAttempt

	start := time.Now()
	if err := w.Abort(); err != nil {
		t.Fatalf("Abort() unexpected error: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Abort() took %v, want prompt cancellation of backoff sleep", elapsed)
	}
	if got := srv.inFlight.Load(); got != 0 {
		t.Errorf("in-flight workers after Abort() = %d, want 0", got)
	}
	if got := srv.deleteCount.Load(); got != 1 {
		t.Errorf("DELETE abort count = %d, want 1", got)
	}
}

func TestMultipartWriterConcurrentAbortWithBufferedChunk(t *testing.T) {
	srv := &fakeMultipartServer{}
	rw := defaultReadWriter
	rw.XMLMultipartWorkers = 1
	rw.ChunkSizeMb = 1
	w := newTestMultipartWriter(t.Context(), t, rw, srv, testMultipartWriterOptions{})

	// Buffer a partial chunk so w.currentWorker is non-nil before concurrent Abort() calls.
	if _, err := w.Write([]byte("partial")); err != nil {
		t.Fatalf("Write() unexpected error: %v", err)
	}

	const callers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			errs[idx] = w.Abort()
		}(i)
	}
	close(start)
	wg.Wait()

	for i, gotErr := range errs {
		if gotErr != nil {
			t.Errorf("concurrent Abort() caller %d = %v, want nil", i, gotErr)
		}
	}
	if got := srv.deleteCount.Load(); got != 1 {
		t.Errorf("DELETE abort count = %d, want 1", got)
	}
}

func TestNewMultipartWriterTokenContextTimeout(t *testing.T) {
	t.Run("sets_default_timeout_client", func(t *testing.T) {
		srv := &fakeMultipartServer{}
		var gotClient *http.Client
		tokenGetter := func(ctx context.Context, scopes ...string) (oauth2.TokenSource, error) {
			gotClient, _ = ctx.Value(oauth2.HTTPClient).(*http.Client)
			return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok", Expiry: time.Now().Add(time.Hour)}), nil
		}
		rw := defaultReadWriter
		rw.XMLMultipartWorkers = 1
		rw.ChunkSizeMb = 1
		if _, err := rw.NewMultipartWriter(t.Context(), srv.clientFactory(), tokenGetter, nil); err != nil {
			t.Fatalf("NewMultipartWriter() unexpected error: %v", err)
		}
		if gotClient == nil || gotClient.Timeout != abortRequestTimeout {
			t.Errorf("token context oauth2.HTTPClient = %v, want *http.Client with Timeout %v", gotClient, abortRequestTimeout)
		}
	})

	t.Run("preserves_caller_client", func(t *testing.T) {
		srv := &fakeMultipartServer{}
		customClient := &http.Client{Timeout: 5 * time.Second}
		ctx := context.WithValue(t.Context(), oauth2.HTTPClient, customClient)
		var gotClient *http.Client
		tokenGetter := func(ctx context.Context, scopes ...string) (oauth2.TokenSource, error) {
			gotClient, _ = ctx.Value(oauth2.HTTPClient).(*http.Client)
			return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok", Expiry: time.Now().Add(time.Hour)}), nil
		}
		rw := defaultReadWriter
		rw.XMLMultipartWorkers = 1
		rw.ChunkSizeMb = 1
		if _, err := rw.NewMultipartWriter(ctx, srv.clientFactory(), tokenGetter, nil); err != nil {
			t.Fatalf("NewMultipartWriter() unexpected error: %v", err)
		}
		if gotClient != customClient {
			t.Errorf("token context oauth2.HTTPClient = %p, want caller client %p", gotClient, customClient)
		}
	})
}

func TestDefaultJSONCredentialsGetter(t *testing.T) {
	tests := []struct {
		name     string
		jsonData []byte
		wantErr  error
	}{
		{
			name:     "invalid_json",
			jsonData: []byte("not-json"),
			wantErr:  cmpopts.AnyError,
		},
		{
			name:     "unsupported_authorized_user",
			jsonData: []byte(`{"type":"authorized_user"}`),
			wantErr:  errUnsupportedCredentialType,
		},
		{
			name:     "unsupported_impersonated_service_account",
			jsonData: []byte(`{"type":"impersonated_service_account"}`),
			wantErr:  errUnsupportedCredentialType,
		},
		{
			name:     "missing_type",
			jsonData: []byte(`{}`),
			wantErr:  errUnsupportedCredentialType,
		},
		{
			name:     "rejects_oauth_client_config_with_service_account_type",
			jsonData: []byte(`{"type":"service_account","installed":{"client_id":"id","auth_uri":"https://a","token_uri":"https://b"}}`),
			wantErr:  errUnsupportedCredentialType,
		},
		{
			name: "external_account_valid",
			jsonData: []byte(`{
				"type": "external_account",
				"audience": "//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/p/providers/pr",
				"subject_token_type": "urn:ietf:params:oauth:token-type:jwt",
				"token_url": "https://sts.googleapis.com/v1/token",
				"credential_source": {"file": "/tmp/token"}
			}`),
			wantErr: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := defaultJSONCredentialsGetter(t.Context(), tc.jsonData, tokenScope)
			if !cmp.Equal(err, tc.wantErr, cmpopts.EquateErrors()) {
				t.Errorf("defaultJSONCredentialsGetter(%q) error = %v, want %v", tc.jsonData, err, tc.wantErr)
			}
		})
	}
}
