/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/verda-cloud/verdacloud-sdk-go/pkg/verda"
)

func TestIsAuthError(t *testing.T) {
	refreshRejected := &verda.APIError{
		StatusCode: http.StatusBadRequest,
		Code:       "invalid_request",
		Message:    "Refresh token is expired or invalid",
	}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil error", nil, false},
		{"bare refresh rejection", refreshRejected, true},
		{"wrapped refresh rejection", fmt.Errorf(
			"request middleware failed: failed to get authentication token: authentication failed: %w",
			refreshRejected), true},
		{"middleware text only", errors.New(
			"failed to get authentication token: authentication failed: " +
				"API error 400: Refresh token is expired or invalid"), true},
		{"other 400", &verda.APIError{
			StatusCode: http.StatusBadRequest, Message: "unsupported grant type"}, false},
		{"not found", &verda.APIError{
			StatusCode: http.StatusNotFound, Message: "instance not found"}, false},
		{"unrelated", errors.New("connection refused"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isAuthError(tc.err); got != tc.want {
				t.Errorf("isAuthError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestVerdaClientRecoversFromRejectedRefresh reproduces the
// Nov 29, 2026 manager freeze against a mock Verda API: the
// SDK's stored refresh token is rejected, and the client must
// fall back to a fresh client-credentials grant and retry.
func TestVerdaClientRecoversFromRejectedRefresh(t *testing.T) {
	var mu sync.Mutex
	grants := map[string]int{}
	writeBody := func(w http.ResponseWriter, body string) {
		if _, err := fmt.Fprint(w, body); err != nil {
			t.Errorf("write response body: %v", err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/oauth2/token") {
			var body struct {
				GrantType string `json:"grant_type"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode token request: %v", err)
			}
			mu.Lock()
			grants[body.GrantType]++
			n := grants[body.GrantType]
			mu.Unlock()
			switch body.GrantType {
			case "client_credentials":
				if n == 1 {
					// First grant: an already-expired access
					// token with a refresh token, so the next
					// call takes the refresh path.
					writeBody(w, `{"access_token":"a1","refresh_token":"r1","token_type":"Bearer","expires_in":0}`)
				} else {
					writeBody(w, `{"access_token":"a2","refresh_token":"r2","token_type":"Bearer","expires_in":3600}`)
				}
			case "refresh_token":
				w.WriteHeader(http.StatusBadRequest)
				writeBody(w, `{"code":"invalid_request","message":"Refresh token is expired or invalid"}`)
			default:
				w.WriteHeader(http.StatusBadRequest)
				writeBody(w, `{"code":"invalid_request","message":"unsupported grant type"}`)
			}
			return
		}
		writeBody(w, `[]`)
	}))
	defer srv.Close()

	sdk, err := verda.NewClient(
		verda.WithBaseURL(srv.URL+"/v1"),
		verda.WithClientID("test-id"),
		verda.WithClientSecret("test-secret"),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	c := &verdaClient{sdk: sdk}
	ctx := context.Background()

	// First call authenticates with client credentials and
	// stores the short-lived token.
	if _, err := c.ListInstances(ctx, nil); err != nil {
		t.Fatalf("first ListInstances: %v", err)
	}
	// Second call takes the refresh path, is rejected, and must
	// recover through a fresh credentials grant.
	if _, err := c.ListInstances(ctx, nil); err != nil {
		t.Fatalf("second ListInstances (after rejected refresh): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if grants["refresh_token"] != 1 {
		t.Errorf("refresh grants = %d, want 1", grants["refresh_token"])
	}
	if grants["client_credentials"] != 2 {
		t.Errorf("client_credentials grants = %d, want 2 (initial + fallback)", grants["client_credentials"])
	}
}
