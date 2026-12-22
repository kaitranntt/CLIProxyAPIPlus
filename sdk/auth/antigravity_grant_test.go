package auth

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestAntigravityGrantCredentialsResolutionAndRefreshCredential(t *testing.T) {
	t.Setenv(antigravity.ClientIDEnv, "")
	t.Setenv(antigravity.ClientSecretEnv, "")

	id, secret := AntigravityOAuthClientCredentials(nil)
	if id != antigravity.DefaultClientID || secret != antigravity.DefaultClientSecret {
		t.Fatalf("default credentials = (%q, %q), want (%q, %q)", id, secret, antigravity.DefaultClientID, antigravity.DefaultClientSecret)
	}

	t.Setenv(antigravity.ClientIDEnv, "runtime-env-client-id")
	t.Setenv(antigravity.ClientSecretEnv, "runtime-env-client-secret")

	envForm := AntigravityAICodeGrantForm("rt-env")
	if got := envForm.Get("client_id"); got != "runtime-env-client-id" {
		t.Fatalf("AntigravityAICodeGrantForm client_id = %q, want runtime-env-client-id", got)
	}
	if got := envForm.Get("client_secret"); got != "runtime-env-client-secret" {
		t.Fatalf("AntigravityAICodeGrantForm client_secret = %q, want runtime-env-client-secret", got)
	}

	var mu sync.Mutex
	var captured []url.Values
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			body, _ := io.ReadAll(req.Body)
			form, _ := url.ParseQuery(string(body))
			mu.Lock()
			captured = append(captured, form)
			mu.Unlock()
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"new-tok","refresh_token":"new-rt","expires_in":3600,"token_type":"Bearer"}`)),
			}, nil
		}),
	}

	// Per-credential metadata takes precedence over runtime env.
	authMeta := &cliproxyauth.Auth{
		ID:       "ag-meta",
		Provider: "antigravity",
		Metadata: map[string]any{
			"refresh_token": "rt-meta",
			"client_id":     "meta-client-id",
			"client_secret": "meta-client-secret",
		},
	}
	resMeta, errMeta := RefreshCredential(context.Background(), nil, authMeta, client)
	if errMeta != nil || !resMeta.Acquired {
		t.Fatalf("RefreshCredential(meta) = (%+v, %v), want acquired without error", resMeta, errMeta)
	}

	// Without metadata client_id/client_secret, RefreshCredential falls back to runtime env.
	authEnv := &cliproxyauth.Auth{
		ID:       "ag-env",
		Provider: "antigravity",
		Metadata: map[string]any{
			"refresh_token": "rt-env",
		},
	}
	resEnv, errEnv := RefreshCredential(context.Background(), nil, authEnv, client)
	if errEnv != nil || !resEnv.Acquired {
		t.Fatalf("RefreshCredential(env) = (%+v, %v), want acquired without error", resEnv, errEnv)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 2 {
		t.Fatalf("captured %d requests, want 2", len(captured))
	}
	if captured[0].Get("client_id") != "meta-client-id" || captured[0].Get("client_secret") != "meta-client-secret" {
		t.Fatalf("meta request form = %v, want meta client_id/client_secret", captured[0])
	}
	if captured[1].Get("client_id") != "runtime-env-client-id" || captured[1].Get("client_secret") != "runtime-env-client-secret" {
		t.Fatalf("env request form = %v, want runtime-env client_id/client_secret", captured[1])
	}
}
