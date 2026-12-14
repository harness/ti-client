package client

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"testing"

	v2types "github.com/harness/ti-client/chrysalis/types"
	ittypes "github.com/harness/ti-client/it/types"
	"github.com/harness/ti-client/types"
)

func TestGetTestTimesSignaturesIncludeEnableAverages(t *testing.T) {
	t.Run("client interface", func(t *testing.T) {
		method, ok := reflect.TypeOf((*Client)(nil)).Elem().MethodByName("GetTestTimes")
		if !ok {
			t.Fatal("GetTestTimes method not found on Client interface")
		}

		if got, want := method.Type.NumIn(), 5; got != want {
			t.Fatalf("Client.GetTestTimes should accept 5 inputs, got %d", got)
		}

		if got := method.Type.In(4).Kind(); got != reflect.Bool {
			t.Fatalf("Client.GetTestTimes last input should be bool, got %s", got)
		}
	})

	t.Run("http client implementation", func(t *testing.T) {
		method, ok := reflect.TypeOf(&HTTPClient{}).MethodByName("GetTestTimes")
		if !ok {
			t.Fatal("GetTestTimes method not found on HTTPClient")
		}

		if got, want := method.Type.NumIn(), 6; got != want {
			t.Fatalf("HTTPClient.GetTestTimes should accept 6 inputs including receiver, got %d", got)
		}

		if got := method.Type.In(5).Kind(); got != reflect.Bool {
			t.Fatalf("HTTPClient.GetTestTimes last input should be bool, got %s", got)
		}
	})
}

func TestGetTestTimesSendsEnableAveragesQueryParam(t *testing.T) {
	var (
		gotPath           string
		gotBuildStartTime string
		gotEnableAverages string
		gotRequestPayload types.GetTestTimesReq
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotBuildStartTime = r.URL.Query().Get("buildStartTime")
		gotEnableAverages = r.URL.Query().Get("enableAverages")
		if err := json.NewDecoder(r.Body).Decode(&gotRequestPayload); err != nil {
			t.Errorf("failed to decode request body: %v", err)
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(types.GetTestTimesResp{
			FileTimeMap: map[string]int{"pkg/test.go": 42},
		}); err != nil {
			t.Errorf("failed to encode response: %v", err)
		}
	}))
	defer server.Close()

	c := &HTTPClient{
		Client:         server.Client(),
		Endpoint:       server.URL,
		Token:          "token",
		AccountID:      "account",
		OrgID:          "org",
		ProjectID:      "project",
		PipelineID:     "pipeline",
		BuildID:        "build",
		StageID:        "stage",
		ParentUniqueID: "parent",
	}

	resp, err := c.GetTestTimes(
		context.Background(),
		"step",
		&types.GetTestTimesReq{IncludeFilename: true},
		1710000000,
		true,
	)
	if err != nil {
		t.Fatalf("GetTestTimes returned error: %v", err)
	}

	if gotPath != "/tests/timedata" {
		t.Fatalf("GetTestTimes should request /tests/timedata, got %q", gotPath)
	}

	if gotBuildStartTime != "1710000000" {
		t.Fatalf("GetTestTimes should send buildStartTime query param, got %q", gotBuildStartTime)
	}

	if gotEnableAverages != "true" {
		t.Fatalf("GetTestTimes should send enableAverages=true, got %q", gotEnableAverages)
	}

	if !gotRequestPayload.IncludeFilename {
		t.Fatal("GetTestTimes should preserve the request payload")
	}

	if got := resp.FileTimeMap["pkg/test.go"]; got != 42 {
		t.Fatalf("GetTestTimes should decode response body, got %d", got)
	}
}

func decodeRequestBody(t *testing.T, r *http.Request) []byte {
	t.Helper()

	var reader io.Reader = r.Body
	if r.Header.Get("Content-Encoding") == "gzip" {
		gr, err := gzip.NewReader(r.Body)
		if err != nil {
			t.Fatalf("failed to create gzip reader: %v", err)
		}
		defer gr.Close()
		reader = gr
	}

	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("failed to read request body: %v", err)
	}
	return body
}

func noAutoGzipClient() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableCompression: true}}
}

func TestRequestsSendGzipBodies(t *testing.T) {
	t.Run("Write sends gzip body", func(t *testing.T) {
		var gotEncoding string
		var gotAcceptEncoding string

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotEncoding = r.Header.Get("Content-Encoding")
			gotAcceptEncoding = r.Header.Get("Accept-Encoding")
			var gotTests []*types.TestCase
			if err := json.Unmarshal(decodeRequestBody(t, r), &gotTests); err != nil {
				t.Fatalf("failed to decode request body: %v", err)
			}
			if len(gotTests) != 1 || gotTests[0].Name != "testOne" {
				t.Fatalf("Write should preserve payload, got %+v", gotTests)
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		defer server.Close()

		c := &HTTPClient{
			Client:     noAutoGzipClient(),
			Endpoint:   server.URL,
			Token:      "token",
			AccountID:  "account",
			OrgID:      "org",
			ProjectID:  "project",
			PipelineID: "pipeline",
			BuildID:    "build",
			StageID:    "stage",
			Repo:       "repo",
			Sha:        "sha",
		}

		err := c.Write(context.Background(), "step", "junit", []*types.TestCase{{Name: "testOne"}})
		if err != nil {
			t.Fatalf("Write returned error: %v", err)
		}

		if gotEncoding != "gzip" {
			t.Fatalf("Write should set Content-Encoding=gzip when enabled, got %q", gotEncoding)
		}
		if gotAcceptEncoding != "gzip" {
			t.Fatalf("Write should set Accept-Encoding=gzip when gzip is enabled, got %q", gotAcceptEncoding)
		}
	})

	t.Run("UploadCgV2 sends gzip body", func(t *testing.T) {
		var (
			gotEncoding       string
			gotAcceptEncoding string
			gotPath           string
			gotRepo           string
		)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotEncoding = r.Header.Get("Content-Encoding")
			gotAcceptEncoding = r.Header.Get("Accept-Encoding")
			gotPath = r.URL.Path

			var req v2types.UploadCgRequest
			if err := json.Unmarshal(decodeRequestBody(t, r), &req); err != nil {
				t.Fatalf("failed to decode request body: %v", err)
			}
			gotRepo = req.Identifier.Repo
			w.WriteHeader(http.StatusAccepted)
		}))
		defer server.Close()

		c := &HTTPClient{
			Client:     noAutoGzipClient(),
			Endpoint:   server.URL,
			Token:      "token",
			AccountID:  "account",
			OrgID:      "org",
			ProjectID:  "project",
			PipelineID: "pipeline",
			BuildID:    "build",
			StageID:    "stage",
			Repo:       "repo",
		}

		err := c.UploadCgV2(
			context.Background(),
			v2types.UploadCgRequest{Identifier: v2types.Identifier{Repo: "repo"}},
			"step",
			123,
			url.QueryEscape("feature"),
			url.QueryEscape("main"),
		)
		if err != nil {
			t.Fatalf("UploadCgV2 returned error: %v", err)
		}

		if gotEncoding != "gzip" {
			t.Fatalf("UploadCgV2 should set Content-Encoding=gzip when enabled, got %q", gotEncoding)
		}
		if gotAcceptEncoding != "gzip" {
			t.Fatalf("UploadCgV2 should set Accept-Encoding=gzip when gzip is enabled, got %q", gotAcceptEncoding)
		}
		if gotPath != "/v2/uploadcg" {
			t.Fatalf("UploadCgV2 should call /v2/uploadcg, got %q", gotPath)
		}
		if gotRepo != "repo" {
			t.Fatalf("UploadCgV2 should preserve payload, got repo %q", gotRepo)
		}
	})

	t.Run("SelectIT posts JSON body", func(t *testing.T) {
		var (
			gotEncoding  string
			gotPath      string
			gotAccountID string
			gotRepoURL   string
		)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotEncoding = r.Header.Get("Content-Encoding")
			gotPath = r.URL.Path
			gotAccountID = r.URL.Query().Get("accountId")

			var req ittypes.SelectITRequest
			if err := json.Unmarshal(decodeRequestBody(t, r), &req); err != nil {
				t.Fatalf("failed to decode request body: %v", err)
			}
			gotRepoURL = req.TestRepoURL
			_ = json.NewEncoder(w).Encode(types.SkipTestResponse{
				SkipTests:   []string{"pkg.TestA"},
				FailedTests: []string{"pkg.TestB"},
			})
		}))
		defer server.Close()

		c := &HTTPClient{
			Client:    noAutoGzipClient(),
			Endpoint:  server.URL,
			Token:     "token",
			AccountID: "account",
		}

		resp, err := c.SelectIT(context.Background(), ittypes.SelectITRequest{
			TestRepoURL: "https://github.com/org/tests.git",
			Files:       map[string]string{"src/TestA.java": "abc123"},
			Deployment: []ittypes.DeployedRepo{
				{RepoURL: "https://github.com/org/svc.git", RepoUUID: "uuid-1"},
			},
		})
		if err != nil {
			t.Fatalf("SelectIT returned error: %v", err)
		}

		// harness-ti /it/select decodes JSON directly (no gzip middleware), so
		// SelectIT must send uncompressed JSON.
		if gotEncoding != "" {
			t.Fatalf("SelectIT should not set Content-Encoding, got %q", gotEncoding)
		}
		if gotPath != "/it/select" {
			t.Fatalf("SelectIT should call /it/select, got %q", gotPath)
		}
		if gotAccountID != "account" {
			t.Fatalf("SelectIT should send accountId query param, got %q", gotAccountID)
		}
		if gotRepoURL != "https://github.com/org/tests.git" {
			t.Fatalf("SelectIT should preserve payload, got test_repo_url %q", gotRepoURL)
		}
		if len(resp.SkipTests) != 1 || resp.SkipTests[0] != "pkg.TestA" {
			t.Fatalf("SelectIT should decode skipTests, got %+v", resp.SkipTests)
		}
		if len(resp.FailedTests) != 1 || resp.FailedTests[0] != "pkg.TestB" {
			t.Fatalf("SelectIT should decode failedTests, got %+v", resp.FailedTests)
		}
	})
}

func TestSelectTestsHandlesGzipResponses(t *testing.T) {
	var gotAcceptEncoding string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAcceptEncoding = r.Header.Get("Accept-Encoding")
		var request types.SelectTestsReq
		if err := json.Unmarshal(decodeRequestBody(t, r), &request); err != nil {
			t.Fatalf("failed to decode request body: %v", err)
		}

		var compressed bytes.Buffer
		gz := gzip.NewWriter(&compressed)
		err := json.NewEncoder(gz).Encode(types.SelectTestsResp{
			Tests: []types.RunnableTest{
				{Pkg: "pkg", Method: "TestOne"},
			},
		})
		if err != nil {
			t.Fatalf("failed to encode gzip response: %v", err)
		}
		if err := gz.Close(); err != nil {
			t.Fatalf("failed to close gzip writer: %v", err)
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(compressed.Bytes()); err != nil {
			t.Fatalf("failed to write response: %v", err)
		}
	}))
	defer server.Close()

	c := &HTTPClient{
		Client:         noAutoGzipClient(),
		Endpoint:       server.URL,
		Token:          "token",
		AccountID:      "account",
		OrgID:          "org",
		ProjectID:      "project",
		PipelineID:     "pipeline",
		BuildID:        "build",
		StageID:        "stage",
		Repo:           "repo",
		Sha:            "sha",
		ParentUniqueID: "parent",
	}

	resp, err := c.SelectTests(
		context.Background(),
		"step",
		"feature",
		"main",
		&types.SelectTestsReq{Files: []types.File{{Name: "main.go"}}},
		false,
	)
	if err != nil {
		t.Fatalf("SelectTests returned error: %v", err)
	}

	if gotAcceptEncoding != "gzip" {
		t.Fatalf("SelectTests should set Accept-Encoding=gzip when gzip is enabled, got %q", gotAcceptEncoding)
	}
	if len(resp.Tests) != 1 || resp.Tests[0].Pkg != "pkg" || resp.Tests[0].Method != "TestOne" {
		t.Fatalf("SelectTests should transparently decode gzip response, got %+v", resp.Tests)
	}
}

func TestEncodeJSONBody(t *testing.T) {
	t.Run("nil body", func(t *testing.T) {
		reader, encoding, err := encodeJSONBody(nil, true)
		if err != nil {
			t.Fatalf("encodeJSONBody returned error: %v", err)
		}
		if reader != nil || encoding != "" {
			t.Fatalf("nil body should return nil reader and empty encoding, got reader=%v encoding=%q", reader, encoding)
		}
	})

	t.Run("plain json", func(t *testing.T) {
		reader, encoding, err := encodeJSONBody(map[string]string{"hello": "world"}, false)
		if err != nil {
			t.Fatalf("encodeJSONBody returned error: %v", err)
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("failed to read body: %v", err)
		}
		if encoding != "" {
			t.Fatalf("plain body should not set encoding, got %q", encoding)
		}
		if string(body) != "{\"hello\":\"world\"}\n" {
			t.Fatalf("unexpected plain json body: %q", string(body))
		}
	})

	t.Run("gzip json", func(t *testing.T) {
		reader, encoding, err := encodeJSONBody(map[string]string{"hello": "world"}, true)
		if err != nil {
			t.Fatalf("encodeJSONBody returned error: %v", err)
		}
		if encoding != "gzip" {
			t.Fatalf("gzip body should set encoding, got %q", encoding)
		}

		gr, err := gzip.NewReader(reader)
		if err != nil {
			t.Fatalf("failed to create gzip reader: %v", err)
		}
		defer gr.Close()
		body, err := io.ReadAll(gr)
		if err != nil {
			t.Fatalf("failed to read gzip body: %v", err)
		}
		if string(body) != "{\"hello\":\"world\"}\n" {
			t.Fatalf("unexpected gzip json body: %q", string(body))
		}
	})

	t.Run("json encode error", func(t *testing.T) {
		_, _, err := encodeJSONBody(make(chan int), false)
		if err == nil {
			t.Fatal("encodeJSONBody should return an error for unsupported JSON values")
		}
	})
}

func TestResponseBodyReader(t *testing.T) {
	t.Run("plain response body", func(t *testing.T) {
		reader, closeReader, err := responseBodyReader(bytes.NewBufferString("plain"), "")
		if err != nil {
			t.Fatalf("responseBodyReader returned error: %v", err)
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("failed to read body: %v", err)
		}
		if string(body) != "plain" {
			t.Fatalf("unexpected body: %q", string(body))
		}
		if err := closeReader(); err != nil {
			t.Fatalf("plain close should not fail: %v", err)
		}
	})

	t.Run("gzip response body", func(t *testing.T) {
		var compressed bytes.Buffer
		gz := gzip.NewWriter(&compressed)
		if _, err := gz.Write([]byte("compressed")); err != nil {
			t.Fatalf("failed to write gzip body: %v", err)
		}
		if err := gz.Close(); err != nil {
			t.Fatalf("failed to close gzip writer: %v", err)
		}

		reader, closeReader, err := responseBodyReader(&compressed, "gzip")
		if err != nil {
			t.Fatalf("responseBodyReader returned error: %v", err)
		}
		body, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("failed to read gzip body: %v", err)
		}
		if string(body) != "compressed" {
			t.Fatalf("unexpected gzip body: %q", string(body))
		}
		if err := closeReader(); err != nil {
			t.Fatalf("gzip close should not fail: %v", err)
		}
	})

	t.Run("invalid gzip response body", func(t *testing.T) {
		_, _, err := responseBodyReader(bytes.NewBufferString("not gzip"), "gzip")
		if err == nil {
			t.Fatal("responseBodyReader should return an error for invalid gzip")
		}
	})
}

func TestCoverageEnabledDefaultsToFalse(t *testing.T) {
	cases := []struct {
		name            string
		tiCoverage      string
		disableCoverage string
		want            bool
	}{
		{name: "nothing set defaults to off", want: false},
		{name: "explicit true", tiCoverage: "true", want: true},
		{name: "numeric true", tiCoverage: "1", want: true},
		{name: "yes", tiCoverage: "YES", want: true},
		{name: "padded and mixed case", tiCoverage: "  True  ", want: true},
		{name: "explicit false", tiCoverage: "false", want: false},
		{name: "unrecognised value is off", tiCoverage: "maybe", want: false},
		{name: "disable wins over enable", tiCoverage: "true", disableCoverage: "1", want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.tiCoverage == "" {
				t.Setenv(coverageEnabledEnvVar, "")
				os.Unsetenv(coverageEnabledEnvVar)
			} else {
				t.Setenv(coverageEnabledEnvVar, tc.tiCoverage)
			}
			if tc.disableCoverage == "" {
				t.Setenv(disableCoverageEnvVar, "")
				os.Unsetenv(disableCoverageEnvVar)
			} else {
				t.Setenv(disableCoverageEnvVar, tc.disableCoverage)
			}

			if got := coverageEnabled(); got != tc.want {
				t.Fatalf("coverageEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSelectionEndpointsIncludeRepoIdentityQueryParams(t *testing.T) {
	tests := []struct {
		name           string
		provider       string
		owner          string
		identifier     string
		wantHasParams  bool
		wantRawEncoded string
	}{
		{
			name:          "empty fields omit repo identity params",
			wantHasParams: false,
		},
		{
			name:          "github repo identity",
			provider:      "github",
			owner:         "my-org",
			identifier:    "my-repo",
			wantHasParams: true,
		},
		{
			name:           "gitlab nested group owner is URL escaped",
			provider:       "gitlab",
			owner:          "group/sub group/nested",
			identifier:     "service-a",
			wantHasParams:  true,
			wantRawEncoded: "repoOwner=group%2Fsub+group%2Fnested",
		},
		{
			name:           "harness code repo identity is URL escaped",
			provider:       "Harness",
			owner:          "acc-1/org-1/proj-1",
			identifier:     "backend",
			wantHasParams:  true,
			wantRawEncoded: "repoOwner=acc-1%2Forg-1%2Fproj-1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPaths []string
			var gotRawQueries []string
			var gotQueries []url.Values

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPaths = append(gotPaths, r.URL.Path)
				gotRawQueries = append(gotRawQueries, r.URL.RawQuery)
				gotQueries = append(gotQueries, r.URL.Query())
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/v2/select" {
					_ = json.NewEncoder(w).Encode(types.SkipTestResponse{SkipTests: []string{}, FailedTests: []string{}})
					return
				}
				_ = json.NewEncoder(w).Encode(v2types.SelectAndSplitResponse{Parallelism: 1})
			}))
			defer srv.Close()

			c := NewHTTPClient(
				srv.URL, "token", "acc", "org", "proj", "pipe", "build1", "stage1",
				"https://github.com/o/r.git", "sha1", "", false, "", "", "", "parent1",
			)
			c.RepoProvider = tt.provider
			c.RepoOwner = tt.owner
			c.RepoIdentifier = tt.identifier

			_, err := c.GetSkipTests(context.Background(), v2types.SkipTestsRequest{
				Files: map[string]uint64{"a.go": 1},
			})
			if err != nil {
				t.Fatalf("GetSkipTests() error = %v", err)
			}

			_, err = c.SelectAndSplit(context.Background(), v2types.SelectAndSplitRequest{
				Files:       map[string]uint64{"a.go": 1},
				AllTests:    []string{"a_test.go"},
				SplitConfig: v2types.SplitConfig{MaxStages: 2},
			})
			if err != nil {
				t.Fatalf("SelectAndSplit() error = %v", err)
			}

			if len(gotQueries) != 2 {
				t.Fatalf("expected 2 requests, got %d", len(gotQueries))
			}

			for i, q := range gotQueries {
				if !tt.wantHasParams {
					if q.Has("repoProvider") || q.Has("repoOwner") || q.Has("repoIdentifier") {
						t.Errorf("request %d (%s) unexpectedly included repo identity params: %s", i, gotPaths[i], gotRawQueries[i])
					}
					continue
				}
				if got := q.Get("repoProvider"); got != tt.provider {
					t.Errorf("request %d (%s) repoProvider = %q, want %q", i, gotPaths[i], got, tt.provider)
				}
				if got := q.Get("repoOwner"); got != tt.owner {
					t.Errorf("request %d (%s) repoOwner = %q, want %q", i, gotPaths[i], got, tt.owner)
				}
				if got := q.Get("repoIdentifier"); got != tt.identifier {
					t.Errorf("request %d (%s) repoIdentifier = %q, want %q", i, gotPaths[i], got, tt.identifier)
				}
				if tt.wantRawEncoded != "" && !bytes.Contains([]byte(gotRawQueries[i]), []byte(tt.wantRawEncoded)) {
					t.Errorf("request %d (%s) raw query %q missing %q", i, gotPaths[i], gotRawQueries[i], tt.wantRawEncoded)
				}
			}
		})
	}
}
