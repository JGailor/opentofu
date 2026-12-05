// Copyright (c) The OpenTofu Authors
// SPDX-License-Identifier: MPL-2.0

package gcloudauth

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const fakeToken = "ya29.fake-token-value-for-tests"

// fakeGcloud installs a gcloud on PATH that answers config-helper as told by
// FAKE_GCLOUD_MODE and FAKE_GCLOUD_EXPIRY, appends its arguments to a calls
// file, and returns a function that counts those calls.
func fakeGcloud(t *testing.T, mode string, expiry time.Time) (calls func() []string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake gcloud is a shell script")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	script := `#!/bin/sh
echo "$*" >> "$FAKE_GCLOUD_CALLS"
case "$FAKE_GCLOUD_MODE" in
  ok)
    printf '{"configuration":{"active_configuration":"vento-staging"},"credential":{"access_token":"%s","token_expiry":"%s"}}\n' "$FAKE_GCLOUD_TOKEN" "$FAKE_GCLOUD_EXPIRY" ;;
  notoken)
    printf '{"configuration":{"active_configuration":"vento-staging"},"credential":{}}\n' ;;
  fail)
    echo "ERROR: (gcloud.config.config-helper) Reauthentication failed. cannot prompt during non-interactive execution." >&2
    exit 1 ;;
  tokenthenfail)
    printf '{"credential":{"access_token":"%s"}}\n' "$FAKE_GCLOUD_TOKEN"
    echo "ERROR: something after the token" >&2
    exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gcloud"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv(EnvGcloudPath, "")
	t.Setenv("FAKE_GCLOUD_CALLS", log)
	t.Setenv("FAKE_GCLOUD_MODE", mode)
	t.Setenv("FAKE_GCLOUD_TOKEN", fakeToken)
	t.Setenv("FAKE_GCLOUD_EXPIRY", expiry.UTC().Format(time.RFC3339))
	t.Setenv("CLOUDSDK_ACTIVE_CONFIG_NAME", "vento-staging")
	return func() []string {
		b, err := os.ReadFile(log)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
}

func TestTokenSourceParsesTokenAndExpiry(t *testing.T) {
	expiry := time.Now().Add(45 * time.Minute).Truncate(time.Second)
	calls := fakeGcloud(t, "ok", expiry)

	tok, err := TokenSource().Token()
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != fakeToken {
		t.Errorf("access token %q, want the fake's", tok.AccessToken)
	}
	if !tok.Expiry.Equal(expiry) {
		t.Errorf("expiry %s, want %s", tok.Expiry, expiry)
	}
	got := calls()
	if len(got) != 1 || got[0] != "config config-helper --format=json --min-expiry=15m" {
		t.Errorf("gcloud calls %q", got)
	}
}

func TestTokenSourceReusesUntilTenMinutesBeforeExpiry(t *testing.T) {
	// 11 minutes left: still good for a minute, so reused.
	calls := fakeGcloud(t, "ok", time.Now().Add(11*time.Minute))
	ts := TokenSource()
	for range 3 {
		if _, err := ts.Token(); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(calls()); n != 1 {
		t.Fatalf("11 minutes before expiry: gcloud called %d times for 3 tokens, want 1", n)
	}

	// 9 minutes left: inside the 10-minute margin, so every call asks again.
	calls = fakeGcloud(t, "ok", time.Now().Add(9*time.Minute))
	ts = TokenSource()
	for range 3 {
		if _, err := ts.Token(); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(calls()); n != 3 {
		t.Fatalf("9 minutes before expiry: gcloud called %d times for 3 tokens, want 3", n)
	}
}

func TestTokenSourceErrors(t *testing.T) {
	t.Run("gcloud missing", func(t *testing.T) {
		fakeGcloud(t, "ok", time.Now().Add(time.Hour))
		t.Setenv("PATH", t.TempDir())
		_, err := TokenSource().Token()
		wantErr(t, err, "gcloud was not found on PATH", EnvGcloudPath)
	})
	t.Run("TOFU_GCLOUD_PATH missing", func(t *testing.T) {
		fakeGcloud(t, "ok", time.Now().Add(time.Hour))
		t.Setenv(EnvGcloudPath, filepath.Join(t.TempDir(), "gcloud"))
		_, err := TokenSource().Token()
		wantErr(t, err, `gcloud configuration "vento-staging"`, "gcloud auth login")
	})
	t.Run("non-zero exit", func(t *testing.T) {
		fakeGcloud(t, "fail", time.Now().Add(time.Hour))
		_, err := TokenSource().Token()
		wantErr(t, err, `gcloud configuration "vento-staging"`, "gcloud auth login", "Reauthentication failed")
	})
	t.Run("non-zero exit after printing a token", func(t *testing.T) {
		// wantErr also checks the error does not contain the token.
		fakeGcloud(t, "tokenthenfail", time.Now().Add(time.Hour))
		_, err := TokenSource().Token()
		wantErr(t, err, "gcloud auth login", "something after the token")
	})
	t.Run("no token in the output", func(t *testing.T) {
		fakeGcloud(t, "notoken", time.Now().Add(time.Hour))
		_, err := TokenSource().Token()
		wantErr(t, err, `gcloud configuration "vento-staging" has no access token`, "gcloud auth login")
	})
}

func wantErr(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("error %q does not contain %q", err, p)
		}
	}
	if strings.Contains(err.Error(), fakeToken) {
		t.Errorf("error contains the token: %q", err)
	}
}

func TestTokenIsNeverLogged(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	t.Setenv("TF_LOG", "trace")
	resetExported(t)
	t.Setenv(EnvEnable, "1")
	unsetEnv(t, EnvProviderToken)

	fakeGcloud(t, "ok", time.Now().Add(time.Hour))
	if _, err := TokenSource().Token(); err != nil {
		t.Fatal(err)
	}
	if err := ExportForProviders(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Something was logged, so the absence below means something.
	if !strings.Contains(buf.String(), "gcloudauth: got a token") {
		t.Fatalf("nothing logged: %q", buf.String())
	}
	if strings.Contains(buf.String(), fakeToken) {
		t.Errorf("the token is in the log: %q", buf.String())
	}
}

func TestExportForProviders(t *testing.T) {
	t.Run("off", func(t *testing.T) {
		calls := fakeGcloud(t, "ok", time.Now().Add(time.Hour))
		resetExported(t)
		t.Setenv(EnvEnable, "")
		unsetEnv(t, EnvProviderToken)
		if err := ExportForProviders(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, set := os.LookupEnv(EnvProviderToken); set {
			t.Error("set the token with the bridge off")
		}
		if n := len(calls()); n != 0 {
			t.Errorf("called gcloud %d times with the bridge off", n)
		}
	})
	t.Run("on", func(t *testing.T) {
		calls := fakeGcloud(t, "ok", time.Now().Add(59*time.Minute))
		resetExported(t)
		t.Setenv(EnvEnable, "1")
		unsetEnv(t, EnvProviderToken)
		if err := ExportForProviders(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := os.Getenv(EnvProviderToken); got != fakeToken {
			t.Errorf("%s is %q, want the fake's token", EnvProviderToken, got)
		}
		if !IsExported(fakeToken) || IsExported("some-other-token") {
			t.Error("IsExported does not recognise exactly the exported token")
		}
		if got := calls(); len(got) != 1 || !strings.HasSuffix(got[0], "--min-expiry=55m") {
			t.Errorf("gcloud calls %q, want one with --min-expiry=55m", got)
		}
	})
	t.Run("does not overwrite an existing token", func(t *testing.T) {
		calls := fakeGcloud(t, "ok", time.Now().Add(time.Hour))
		resetExported(t)
		t.Setenv(EnvEnable, "1")
		t.Setenv(EnvProviderToken, "the-users-own-token")
		if err := ExportForProviders(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := os.Getenv(EnvProviderToken); got != "the-users-own-token" {
			t.Errorf("%s overwritten with %q", EnvProviderToken, got)
		}
		if IsExported("the-users-own-token") {
			t.Error("the user's token is treated as the bridge's")
		}
		if n := len(calls()); n != 0 {
			t.Errorf("called gcloud %d times although the token was set", n)
		}
	})
	t.Run("a gcloud failure is returned", func(t *testing.T) {
		fakeGcloud(t, "fail", time.Now().Add(time.Hour))
		resetExported(t)
		t.Setenv(EnvEnable, "1")
		unsetEnv(t, EnvProviderToken)
		wantErr(t, ExportForProviders(context.Background()), "gcloud auth login")
		if _, set := os.LookupEnv(EnvProviderToken); set {
			t.Error("set the token although gcloud failed")
		}
	})
}

func resetExported(t *testing.T) {
	t.Helper()
	exportMu.Lock()
	exported = ""
	exportMu.Unlock()
	t.Cleanup(func() {
		exportMu.Lock()
		exported = ""
		exportMu.Unlock()
	})
}

// unsetEnv unsets key for the test and restores it afterwards.
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "") // registers the restore
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
}

func TestStartsProviders(t *testing.T) {
	for _, sub := range []string{"init", "plan", "apply", "destroy", "import", "refresh", "console", "output", "show", "test", "state list", "state mv"} {
		if !StartsProviders(sub, []string{"tofu", sub}) {
			t.Errorf("%q should start providers", sub)
		}
	}
	for _, sub := range []string{"", "version", "fmt", "validate", "workspace list", "providers lock", "login"} {
		if StartsProviders(sub, []string{"tofu", sub}) {
			t.Errorf("%q should not start providers", sub)
		}
	}
	if StartsProviders("plan", []string{"tofu", "plan", "-help"}) {
		t.Error("plan -help should not call gcloud")
	}
}
