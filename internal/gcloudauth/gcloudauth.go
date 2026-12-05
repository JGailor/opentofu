// Copyright (c) The OpenTofu Authors
// SPDX-License-Identifier: MPL-2.0

// Package gcloudauth lets OpenTofu authenticate to Google Cloud as the
// account the active gcloud configuration is logged in as, so a folder that
// selects a configuration (for example with CLOUDSDK_ACTIVE_CONFIG_NAME in
// .envrc) needs no separate application-default login.
//
// It is opt-in: nothing here runs unless TOFU_GCLOUD_AUTH=1. Tokens come from
// `gcloud config config-helper`, which refreshes them as needed. A token is
// never logged.
//
// This package is specific to this fork.
package gcloudauth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

const (
	// EnvEnable turns the bridge on when set to "1".
	EnvEnable = "TOFU_GCLOUD_AUTH"
	// EnvGcloudPath names the gcloud binary; by default it is found on PATH.
	EnvGcloudPath = "TOFU_GCLOUD_PATH"
	// EnvProviderToken is the variable the hashicorp/google provider reads
	// before any other credential.
	EnvProviderToken = "GOOGLE_OAUTH_ACCESS_TOKEN"

	// earlyExpiry is how long before its expiry a cached token is replaced.
	earlyExpiry = 10 * time.Minute
	// refreshMinExpiry is what the refreshing source asks gcloud for. It must
	// be longer than earlyExpiry: a token with less than earlyExpiry left is
	// already stale to the cache, so asking for exactly earlyExpiry could
	// return a token the cache replaces at once, on every call.
	refreshMinExpiry = 15 * time.Minute
	// providerMinExpiry is what the providers' token is asked for. Providers
	// cannot refresh it, so it should have as much of its hour as possible.
	providerMinExpiry = 55 * time.Minute
	// providerWarnBefore is how long before the providers' token expires a
	// warning is logged.
	providerWarnBefore = 10 * time.Minute
)

// Enabled reports whether TOFU_GCLOUD_AUTH=1.
func Enabled() bool {
	return os.Getenv(EnvEnable) == "1"
}

// TokenSource returns a token source for the active gcloud configuration that
// calls gcloud again only when its token is within 10 minutes of expiring.
func TokenSource() oauth2.TokenSource {
	return oauth2.ReuseTokenSourceWithExpiry(nil, &gcloudSource{minExpiry: refreshMinExpiry}, earlyExpiry)
}

type gcloudSource struct {
	minExpiry time.Duration
}

func (s *gcloudSource) Token() (*oauth2.Token, error) {
	return fetch(context.Background(), s.minExpiry)
}

// helperOutput is the part of `gcloud config config-helper --format=json`
// this package reads.
type helperOutput struct {
	Configuration struct {
		ActiveConfiguration string `json:"active_configuration"`
	} `json:"configuration"`
	Credential struct {
		AccessToken string `json:"access_token"`
		TokenExpiry string `json:"token_expiry"`
	} `json:"credential"`
}

func fetch(ctx context.Context, minExpiry time.Duration) (*oauth2.Token, error) {
	gcloud := os.Getenv(EnvGcloudPath)
	if gcloud == "" {
		path, err := exec.LookPath("gcloud")
		if err != nil {
			return nil, fmt.Errorf("%s=1, but gcloud was not found on PATH; install the Google Cloud CLI, or set %s to its path", EnvEnable, EnvGcloudPath)
		}
		gcloud = path
	}

	args := []string{"config", "config-helper", "--format=json", fmt.Sprintf("--min-expiry=%dm", int(minExpiry/time.Minute))}
	cmd := exec.CommandContext(ctx, gcloud, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// gcloud's stderr says why (an expired login, most often). stdout is
		// never included: on success it holds the token.
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			msg = "\n\ngcloud said:\n" + msg
		}
		return nil, fmt.Errorf("could not get a token from the gcloud configuration %s (%s): %w; run `gcloud auth login`%s",
			configurationName(""), gcloud, err, msg)
	}

	var out helperOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		// The JSON error never quotes the input, so it cannot leak a token.
		return nil, fmt.Errorf("could not read the output of `gcloud config config-helper` for the gcloud configuration %s: %w", configurationName(""), err)
	}
	name := configurationName(out.Configuration.ActiveConfiguration)
	if out.Credential.AccessToken == "" {
		return nil, fmt.Errorf("the gcloud configuration %s has no access token; run `gcloud auth login`", name)
	}
	expiry, err := time.Parse(time.RFC3339, out.Credential.TokenExpiry)
	if err != nil {
		return nil, fmt.Errorf("could not read the token expiry %q from the gcloud configuration %s: %w", out.Credential.TokenExpiry, name, err)
	}

	log.Printf("[DEBUG] gcloudauth: got a token for the gcloud configuration %s, expiring at %s", name, expiry.Format(time.RFC3339))
	return &oauth2.Token{AccessToken: out.Credential.AccessToken, TokenType: "Bearer", Expiry: expiry}, nil
}

// configurationName names the configuration gcloud used: the one its output
// reports, else the one CLOUDSDK_ACTIVE_CONFIG_NAME or gcloud's active_config
// file selects.
func configurationName(reported string) string {
	if reported != "" {
		return fmt.Sprintf("%q", reported)
	}
	if v := os.Getenv("CLOUDSDK_ACTIVE_CONFIG_NAME"); v != "" {
		return fmt.Sprintf("%q", v)
	}
	dir := os.Getenv("CLOUDSDK_CONFIG")
	if dir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(home, ".config", "gcloud")
		}
	}
	if dir != "" {
		if b, err := os.ReadFile(filepath.Join(dir, "active_config")); err == nil && len(bytes.TrimSpace(b)) > 0 {
			return fmt.Sprintf("%q", string(bytes.TrimSpace(b)))
		}
	}
	return "(the active one)"
}

var (
	exportMu sync.Mutex
	exported string
)

// ExportForProviders puts a token for the active gcloud configuration in
// GOOGLE_OAUTH_ACCESS_TOKEN, which provider plugins inherit, unless the bridge
// is off or that variable is already set. The token is asked for with at least
// 55 minutes left, and cannot be refreshed: a warning is logged 10 minutes
// before it expires.
func ExportForProviders(ctx context.Context) error {
	if !Enabled() {
		return nil
	}
	if _, set := os.LookupEnv(EnvProviderToken); set {
		log.Printf("[DEBUG] gcloudauth: %s is already set, so it is left as it is", EnvProviderToken)
		return nil
	}
	tok, err := fetch(ctx, providerMinExpiry)
	if err != nil {
		return err
	}
	if err := os.Setenv(EnvProviderToken, tok.AccessToken); err != nil {
		return fmt.Errorf("could not set %s: %w", EnvProviderToken, err)
	}
	exportMu.Lock()
	exported = tok.AccessToken
	exportMu.Unlock()

	expiry := tok.Expiry
	time.AfterFunc(time.Until(expiry)-providerWarnBefore, func() {
		log.Printf("[WARN] gcloudauth: the providers' gcloud token expires at %s and cannot be refreshed; a run still going then will fail with 401 errors", expiry.Format(time.RFC3339))
	})
	return nil
}

// IsExported reports whether token is the one ExportForProviders set, so the
// gcs backend can tell it from a token the user configured and use its own
// refreshing source instead.
func IsExported(token string) bool {
	exportMu.Lock()
	defer exportMu.Unlock()
	return exported != "" && token == exported
}

// providerCommands are the commands that start provider plugins, and so need
// the providers' token. Others (version, fmt, validate, ...) never call gcloud.
var providerCommands = map[string]bool{
	"init": true, "plan": true, "apply": true, "destroy": true, "import": true,
	"refresh": true, "console": true, "output": true, "show": true, "test": true,
}

// StartsProviders reports whether the subcommand, as cmd/tofu detects it
// ("plan", "state mv", ...), starts providers. A request for help does not.
func StartsProviders(subcommand string, args []string) bool {
	for _, a := range args {
		if a == "-help" || a == "--help" || a == "-h" {
			return false
		}
	}
	if strings.HasPrefix(subcommand, "state ") {
		return true
	}
	return providerCommands[subcommand]
}
