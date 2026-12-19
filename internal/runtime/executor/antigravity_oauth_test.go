package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestAntigravityOAuthClientValueFallsBackToDefaults(t *testing.T) {
	t.Setenv(antigravity.ClientIDEnv, "")
	t.Setenv(antigravity.ClientSecretEnv, "")

	clientID, clientSecret := sdkauth.AntigravityOAuthClientCredentials(nil)
	if clientID != antigravity.DefaultClientID {
		t.Fatalf("client_id = %q, want default", clientID)
	}
	if clientSecret != antigravity.DefaultClientSecret {
		t.Fatalf("client_secret = %q, want default", clientSecret)
	}

	t.Setenv(antigravity.ClientIDEnv, "env-client-id")
	t.Setenv(antigravity.ClientSecretEnv, "env-client-secret")

	clientID, clientSecret = sdkauth.AntigravityOAuthClientCredentials(nil)
	if clientID != "env-client-id" {
		t.Fatalf("client_id with env = %q, want env-client-id", clientID)
	}
	if clientSecret != "env-client-secret" {
		t.Fatalf("client_secret with env = %q, want env-client-secret", clientSecret)
	}

	auth := &cliproxyauth.Auth{
		Metadata: map[string]any{
			"client_id":     "meta-client-id",
			"client_secret": "meta-client-secret",
		},
	}
	clientID, clientSecret = sdkauth.AntigravityOAuthClientCredentials(auth)
	if clientID != "meta-client-id" {
		t.Fatalf("client_id with metadata = %q, want meta-client-id", clientID)
	}
	if clientSecret != "meta-client-secret" {
		t.Fatalf("client_secret with metadata = %q, want meta-client-secret", clientSecret)
	}
}

func TestAntigravityExecutorOAuthRefreshAndAICodeHonorMetadataAndEnv(t *testing.T) {
	resetAntigravityRefreshGroupForTest()
	t.Cleanup(resetAntigravityRefreshGroupForTest)

	var formsMu sync.Mutex
	var recorded []url.Values

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		formsMu.Lock()
		recorded = append(recorded, form)
		formsMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if form.Get("scope") == antigravity.AICodeScope {
			_, _ = io.WriteString(w, `{"access_token":"ai-tok","expires_in":3600,"scope":"`+antigravity.AICodeScope+`"}`)
			return
		}
		_, _ = io.WriteString(w, `{"access_token":"broad-tok","refresh_token":"rt-new","token_type":"Bearer","expires_in":3600}`)
	}))
	defer server.Close()

	serverURL, errParse := url.Parse(server.URL)
	if errParse != nil {
		t.Fatalf("parse server URL: %v", errParse)
	}
	useAntigravityRefreshTestTransport(t, serverURL.Host)

	exec := &AntigravityExecutor{}
	ctx := context.Background()

	// 1. Runtime env overrides package defaults when metadata has no client_id/client_secret.
	t.Setenv(antigravity.ClientIDEnv, "runtime-env-id")
	t.Setenv(antigravity.ClientSecretEnv, "runtime-env-secret")

	envAuth := &cliproxyauth.Auth{
		ID:       "auth-env",
		Provider: "antigravity",
		Metadata: map[string]any{
			"refresh_token": "rt-env",
			"project_id":    "proj-env",
		},
	}
	if _, errAI := exec.exchangeAICodeAccessToken(ctx, envAuth, "rt-env"); errAI != nil {
		t.Fatalf("exchangeAICodeAccessToken(env) error = %v", errAI)
	}
	if _, errRefresh := exec.refreshTokenWithOptions(ctx, envAuth, ctx, false); errRefresh != nil {
		t.Fatalf("refreshTokenWithOptions(env) error = %v", errRefresh)
	}

	// 2. Per-credential metadata overrides runtime env.
	metaAuth := &cliproxyauth.Auth{
		ID:       "auth-meta",
		Provider: "antigravity",
		Metadata: map[string]any{
			"refresh_token": "rt-meta",
			"project_id":    "proj-meta",
			"client_id":     "cred-meta-id",
			"client_secret": "cred-meta-secret",
		},
	}
	if _, errAI := exec.exchangeAICodeAccessToken(ctx, metaAuth, "rt-meta"); errAI != nil {
		t.Fatalf("exchangeAICodeAccessToken(meta) error = %v", errAI)
	}
	if _, errRefresh := exec.refreshTokenWithOptions(ctx, metaAuth, ctx, false); errRefresh != nil {
		t.Fatalf("refreshTokenWithOptions(meta) error = %v", errRefresh)
	}

	formsMu.Lock()
	defer formsMu.Unlock()
	if len(recorded) != 4 {
		t.Fatalf("recorded %d token requests, want 4", len(recorded))
	}
	wants := []struct {
		id     string
		secret string
		scope  string
	}{
		{"runtime-env-id", "runtime-env-secret", antigravity.AICodeScope},
		{"runtime-env-id", "runtime-env-secret", ""},
		{"cred-meta-id", "cred-meta-secret", antigravity.AICodeScope},
		{"cred-meta-id", "cred-meta-secret", ""},
	}
	for i, want := range wants {
		if got := recorded[i].Get("client_id"); got != want.id {
			t.Fatalf("request %d client_id = %q, want %q", i, got, want.id)
		}
		if got := recorded[i].Get("client_secret"); got != want.secret {
			t.Fatalf("request %d client_secret = %q, want %q", i, got, want.secret)
		}
		if got := recorded[i].Get("scope"); got != want.scope {
			t.Fatalf("request %d scope = %q, want %q", i, got, want.scope)
		}
	}
}

func TestAntigravityExecutorRefreshSingleFlightIsolatesDistinctClientIDs(t *testing.T) {
	resetAntigravityRefreshGroupForTest()
	t.Cleanup(resetAntigravityRefreshGroupForTest)

	var calls atomic.Int32
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	seenClientIDs := make([]string, 0, 2)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		cid := form.Get("client_id")
		mu.Lock()
		seenClientIDs = append(seenClientIDs, cid)
		mu.Unlock()

		n := calls.Add(1)
		if n == 1 {
			close(firstStarted)
		} else if n == 2 {
			close(secondStarted)
		}
		<-release

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"tok-`+cid+`","refresh_token":"shared-rt","token_type":"Bearer","expires_in":3600}`)
	}))
	defer server.Close()

	serverURL, errParse := url.Parse(server.URL)
	if errParse != nil {
		t.Fatalf("parse server URL: %v", errParse)
	}
	useAntigravityRefreshTestTransport(t, serverURL.Host)

	exec := &AntigravityExecutor{}
	authA := &cliproxyauth.Auth{
		ID:       "auth-cid-a",
		Provider: "antigravity",
		Metadata: map[string]any{
			"refresh_token": "shared-rt",
			"client_id":     "cid-a",
			"client_secret": "csec-a",
		},
	}
	authB := &cliproxyauth.Auth{
		ID:       "auth-cid-b",
		Provider: "antigravity",
		Metadata: map[string]any{
			"refresh_token": "shared-rt",
			"client_id":     "cid-b",
			"client_secret": "csec-b",
		},
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = exec.refreshTokenWithOptions(context.Background(), authA, context.Background(), false)
	}()
	<-firstStarted
	go func() {
		defer wg.Done()
		_, errs[1] = exec.refreshTokenWithOptions(context.Background(), authB, context.Background(), false)
	}()
	<-secondStarted
	close(release)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("refresh %d error = %v", i, err)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("upstream refresh calls = %d, want 2 (distinct client_id must not share flight)", got)
	}
	joined := strings.Join(seenClientIDs, ",")
	if !strings.Contains(joined, "cid-a") || !strings.Contains(joined, "cid-b") {
		t.Fatalf("seen client_ids = %v, want both cid-a and cid-b", seenClientIDs)
	}
	if got := authA.Metadata["access_token"]; got != "tok-cid-a" {
		t.Fatalf("authA access_token = %v, want tok-cid-a", got)
	}
	if got := authB.Metadata["access_token"]; got != "tok-cid-b" {
		t.Fatalf("authB access_token = %v, want tok-cid-b", got)
	}
}
