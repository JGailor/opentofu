// Copyright (c) The OpenTofu Authors
// SPDX-License-Identifier: MPL-2.0

package gcs

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/opentofu/opentofu/internal/encryption"
	"github.com/opentofu/opentofu/internal/gcloudauth"
	"github.com/opentofu/opentofu/internal/legacy/helper/schema"
)

const gcloudToken = "ya29.from-the-fake-gcloud"

// fakeGcloud puts a gcloud on PATH whose config-helper returns gcloudToken,
// and returns how many times it has been called.
func fakeGcloud(t *testing.T) func() int {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake gcloud is a shell script")
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := `#!/bin/sh
echo x >> "` + calls + `"
printf '{"configuration":{"active_configuration":"test"},"credential":{"access_token":"` + gcloudToken + `","token_expiry":"%s"}}\n' "` +
		time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"
`
	if err := os.WriteFile(filepath.Join(dir, "gcloud"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv(gcloudauth.EnvGcloudPath, "")
	return func() int {
		b, err := os.ReadFile(calls)
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(b), "x")
	}
}

// clearCredentialEnv unsets every variable chooseCredentials reads.
func clearCredentialEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{gcloudauth.EnvEnable, "GOOGLE_OAUTH_ACCESS_TOKEN", "GOOGLE_BACKEND_CREDENTIALS", "GOOGLE_CREDENTIALS"} {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
}

func credentialsFor(t *testing.T, raw map[string]interface{}) (token string, creds string) {
	t.Helper()
	b := New(encryption.StateEncryptionDisabled()).(*Backend)
	if raw == nil {
		raw = map[string]interface{}{}
	}
	raw["bucket"] = "b"
	data := schema.TestResourceDataRaw(t, b.Schema, raw)
	ts, creds := chooseCredentials(data)
	if ts == nil {
		return "", creds
	}
	tok, err := ts.Token()
	if err != nil {
		t.Fatal(err)
	}
	return tok.AccessToken, creds
}

const credsJSON = `{"type":"service_account"}`

func TestChooseCredentialsBridgeOff(t *testing.T) {
	calls := fakeGcloud(t)

	t.Run("nothing configured: application-default credentials, as before", func(t *testing.T) {
		clearCredentialEnv(t)
		if tok, creds := credentialsFor(t, nil); tok != "" || creds != "" {
			t.Errorf("token %q, creds %q; want neither", tok, creds)
		}
	})
	t.Run("GOOGLE_OAUTH_ACCESS_TOKEN", func(t *testing.T) {
		clearCredentialEnv(t)
		t.Setenv("GOOGLE_OAUTH_ACCESS_TOKEN", "env-token")
		if tok, _ := credentialsFor(t, nil); tok != "env-token" {
			t.Errorf("token %q", tok)
		}
	})
	t.Run("GOOGLE_CREDENTIALS", func(t *testing.T) {
		clearCredentialEnv(t)
		t.Setenv("GOOGLE_CREDENTIALS", credsJSON)
		if tok, creds := credentialsFor(t, nil); tok != "" || creds != credsJSON {
			t.Errorf("token %q, creds %q", tok, creds)
		}
	})
	if n := calls(); n != 0 {
		t.Errorf("gcloud called %d times with the bridge off", n)
	}
}

func TestChooseCredentialsBridgeOn(t *testing.T) {
	on := func(t *testing.T) {
		clearCredentialEnv(t)
		t.Setenv(gcloudauth.EnvEnable, "1")
	}

	t.Run("nothing configured: the gcloud configuration", func(t *testing.T) {
		calls := fakeGcloud(t)
		on(t)
		if tok, creds := credentialsFor(t, nil); tok != gcloudToken || creds != "" {
			t.Errorf("token %q, creds %q; want gcloud's token", tok, creds)
		}
		if n := calls(); n != 1 {
			t.Errorf("gcloud called %d times", n)
		}
	})

	explicit := []struct {
		name      string
		raw       map[string]interface{}
		env       map[string]string
		wantToken string
		wantCreds string
	}{
		{name: "access_token", raw: map[string]interface{}{"access_token": "config-token"}, wantToken: "config-token"},
		{name: "a user's GOOGLE_OAUTH_ACCESS_TOKEN", env: map[string]string{"GOOGLE_OAUTH_ACCESS_TOKEN": "users-token"}, wantToken: "users-token"},
		{name: "credentials", raw: map[string]interface{}{"credentials": credsJSON}, wantCreds: credsJSON},
		{name: "GOOGLE_BACKEND_CREDENTIALS", env: map[string]string{"GOOGLE_BACKEND_CREDENTIALS": credsJSON}, wantCreds: credsJSON},
		{name: "GOOGLE_CREDENTIALS", env: map[string]string{"GOOGLE_CREDENTIALS": credsJSON}, wantCreds: credsJSON},
	}
	for _, tc := range explicit {
		t.Run("explicit "+tc.name+" wins", func(t *testing.T) {
			calls := fakeGcloud(t)
			on(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			tok, creds := credentialsFor(t, tc.raw)
			if tok != tc.wantToken || creds != tc.wantCreds {
				t.Errorf("token %q, creds %q; want %q, %q", tok, creds, tc.wantToken, tc.wantCreds)
			}
			if n := calls(); n != 0 {
				t.Errorf("gcloud called %d times despite an explicit credential", n)
			}
		})
	}

	// Last: ExportForProviders leaves the exported token recorded.
	t.Run("the token exported for providers is not taken as the user's", func(t *testing.T) {
		calls := fakeGcloud(t)
		on(t)
		if err := gcloudauth.ExportForProviders(context.Background()); err != nil {
			t.Fatal(err)
		}
		if n := calls(); n != 1 {
			t.Fatalf("export called gcloud %d times", n)
		}
		// The backend's access_token defaults from GOOGLE_OAUTH_ACCESS_TOKEN,
		// which now holds the exported token. It must use the refreshing
		// source, which asks gcloud again, rather than that static token.
		if tok, _ := credentialsFor(t, nil); tok != gcloudToken {
			t.Errorf("token %q", tok)
		}
		if n := calls(); n != 2 {
			t.Errorf("gcloud called %d times in all, want 2: the backend used the static exported token, which cannot refresh", n)
		}
	})
}
