package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tags: config
func TestDefaultValid(t *testing.T) {
	cfg := Default()
	if cfg.Server.MySQLMode != "transparent" {
		t.Fatalf("default mysql mode = %q", cfg.Server.MySQLMode)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config invalid: %v", err)
	}
}

// tags: config
func TestLoadMySQLModeFromEnvironment(t *testing.T) {
	cfg, err := Load(LoadOptions{LookupEnv: func(name string) (string, bool) {
		if name == "DBA_MYSQL_MODE" {
			return "pooled", true
		}
		return "", false
	}})
	if err != nil {
		t.Fatalf("load pooled mode: %v", err)
	}
	if cfg.Server.MySQLMode != "pooled" {
		t.Fatalf("mysql mode = %q", cfg.Server.MySQLMode)
	}
}

// tags: config
func TestValidateRejectsInvalidMySQLMode(t *testing.T) {
	cfg := Default()
	cfg.Server.MySQLMode = "magical"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "server.mysql_mode") {
		t.Fatalf("invalid mysql mode error = %v", err)
	}
}

// tags: config
func TestLoadPrecedenceAndRelativeDataDir(t *testing.T) {
	directory := t.TempDir()
	basePath := filepath.Join(directory, "accelerator.yaml")
	managedPath := filepath.Join(directory, "managed.yaml")
	writeTestFile(t, basePath, `version: 1
server:
  admin_listen: 127.0.0.1:9100
  data_dir: state
logging:
  level: warn
`)
	writeTestFile(t, managedPath, `logging:
  level: error
`)
	flagLevel := "debug"
	cfg, err := Load(LoadOptions{
		Path:        basePath,
		ManagedPath: managedPath,
		Overrides:   Overrides{LogLevel: &flagLevel},
		LookupEnv: func(name string) (string, bool) {
			if name == "DBA_LOG_LEVEL" {
				return "info", true
			}
			return "", false
		},
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Logging.Level != "error" {
		t.Fatalf("managed overlay did not win: %q", cfg.Logging.Level)
	}
	wantDir := filepath.Join(directory, "state")
	if cfg.Server.DataDir != wantDir {
		t.Fatalf("data dir = %q, want %q", cfg.Server.DataDir, wantDir)
	}
}

// tags: config
func TestLoadRejectsUnknownField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.yaml")
	writeTestFile(t, path, "version: 1\nunknown_field: true\n")
	if _, err := Load(LoadOptions{Path: path, LookupEnv: noEnvironment}); err == nil {
		t.Fatal("unknown field was accepted")
	}
}

// tags: config
func TestLoadRejectsInvalidEnvironment(t *testing.T) {
	_, err := Load(LoadOptions{LookupEnv: func(name string) (string, bool) {
		if name == "DBA_MAX_LOGICAL_CONNECTIONS" {
			return "not-a-number", true
		}
		return "", false
	}})
	if err == nil || !strings.Contains(err.Error(), "DBA_MAX_LOGICAL_CONNECTIONS") {
		t.Fatalf("invalid environment error = %v", err)
	}
}

// tags: config
func TestLoadNormalizesRelativeUpstreamCA(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "accelerator.yaml")
	writeTestFile(t, path, `version: 1
upstream:
  enabled: true
  tls_mode: verify-full
  tls_ca_file: certs/ca.pem
  tls_server_name: database.internal
`)
	cfg, err := Load(LoadOptions{Path: path, LookupEnv: noEnvironment})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	want := filepath.Join(directory, "certs", "ca.pem")
	if cfg.Upstream.TLSCAFile != want {
		t.Fatalf("CA path = %q want %q", cfg.Upstream.TLSCAFile, want)
	}
}

// tags: config
func TestValidateRejectsUnsafeUpstreamLimits(t *testing.T) {
	cfg := Default()
	cfg.Upstream.Enabled = true
	cfg.Upstream.ConnectTimeout = "0s"
	cfg.Upstream.TLSMode = "verify-full"
	cfg.Upstream.Host = "127.0.0.1"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "connect_timeout") || !strings.Contains(err.Error(), "tls_ca_file") || !strings.Contains(err.Error(), "tls_server_name") {
		t.Fatalf("validation error = %v", err)
	}
}

// tags: config
func TestPooledListenerRequiresExplicitPrivateBoundaryOptIn(t *testing.T) {
	cfg := Default()
	cfg.Server.MySQLMode = "pooled"
	cfg.Server.MySQLListen = "0.0.0.0:3307"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "mysql_allow_insecure_network") {
		t.Fatalf("public pooled listener error = %v", err)
	}
	cfg.Server.MySQLAllowInsecureNet = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("explicit private-boundary opt-in: %v", err)
	}
}

// tags: config, auth
func TestConsoleBeyondLoopbackRequiresToken(t *testing.T) {
	for address, allowed := range map[string]bool{"127.0.0.1:9090": true, "[::1]:9090": true, "localhost:9090": true, "0.0.0.0:9090": false, "[::]:9090": false, "192.0.2.1:9090": false} {
		cfg := Default()
		cfg.Server.AdminListen, cfg.Server.AdminTokenEnv = address, ""
		if err := cfg.Validate(); (err == nil) != allowed {
			t.Errorf("%s without a token: %v", address, err)
		}
		cfg.Server.AdminTokenEnv = "DBA_ADMIN_TOKEN"
		if err := cfg.Validate(); err != nil {
			t.Errorf("%s with a token: %v", address, err)
		}
	}
}

// The configurations in the repository must load, and stay safe to start from.
// tags: config
func TestShippedConfigurationsAreValid(t *testing.T) {
	for path, network := range map[string]bool{"accelerator.example.yaml": false, "deploy/accelerator.container.yaml": true} {
		cfg, err := Load(LoadOptions{Path: filepath.Join("..", "..", filepath.FromSlash(path)), LookupEnv: func(string) (string, bool) { return "", false }})
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		if cfg.Server.MySQLMode != "pooled" || cfg.Server.AdminTokenEnv == "" || cfg.Limits.MaxUpstreamConnections > 100 {
			t.Errorf("%s: mode=%s token=%q connections=%d", path, cfg.Server.MySQLMode, cfg.Server.AdminTokenEnv, cfg.Limits.MaxUpstreamConnections)
		}
		if local := isLoopbackAddress(cfg.Server.MySQLListen) && isLoopbackAddress(cfg.Server.AdminListen); local == network {
			t.Errorf("%s: listens on %s and %s", path, cfg.Server.MySQLListen, cfg.Server.AdminListen)
		}
	}
}

// tags: config, secrets
func TestSecretCannotBeFormattedOrMarshaled(t *testing.T) {
	cfg := Default()
	cfg.Upstream.Enabled = true
	secrets, err := ResolveSecrets(cfg, func(name string) (string, bool) {
		return "secret-canary", name == cfg.Upstream.PasswordEnv
	})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if secrets.UpstreamPassword.Reveal() != "secret-canary" {
		t.Fatal("secret reveal failed")
	}
	formatted := fmt.Sprintf("%+v", secrets)
	encoded, marshalErr := json.Marshal(secrets.UpstreamPassword)
	if marshalErr != nil {
		t.Fatalf("marshal: %v", marshalErr)
	}
	if strings.Contains(formatted, "secret-canary") || strings.Contains(string(encoded), "secret-canary") {
		t.Fatalf("secret leaked: formatted=%q json=%q", formatted, encoded)
	}
}

// tags: config, secrets, admin_api
func TestAdminTokenIsResolvedAndRedacted(t *testing.T) {
	cfg := Default()
	cfg.Server.AdminTokenEnv = "DBA_ADMIN_TOKEN"
	secrets, err := ResolveSecrets(cfg, func(name string) (string, bool) {
		return "admin-secret-canary", name == "DBA_ADMIN_TOKEN"
	})
	if err != nil {
		t.Fatalf("resolve admin token: %v", err)
	}
	if secrets.AdminToken.Reveal() != "admin-secret-canary" {
		t.Fatal("admin token was not resolved")
	}
	if strings.Contains(fmt.Sprintf("%+v", secrets), "admin-secret-canary") {
		t.Fatal("admin token leaked through formatting")
	}
	cfg.Server.AdminTokenEnv = ""
	if _, err := ResolveSecrets(cfg, noEnvironment); err != nil {
		t.Fatalf("optional admin auth: %v", err)
	}
}

// tags: config, secrets, admin_api
func TestAdminTokenRejectsMissingOrShortValue(t *testing.T) {
	cfg := Default()
	cfg.Server.AdminTokenEnv = "DBA_ADMIN_TOKEN"
	if _, err := ResolveSecrets(cfg, noEnvironment); err == nil {
		t.Fatal("missing admin token was accepted")
	}
	if _, err := ResolveSecrets(cfg, func(string) (string, bool) { return "too-short", true }); err == nil {
		t.Fatal("short admin token was accepted")
	}
}

// tags: config, secrets
func TestPooledClientCredentialIsSeparateAndRedacted(t *testing.T) {
	cfg := Default()
	cfg.Server.MySQLMode = "pooled"
	cfg.Upstream.Enabled = true
	secrets, err := ResolveSecrets(cfg, func(name string) (string, bool) {
		switch name {
		case cfg.Server.MySQLClientPasswordEnv:
			return "client-secret-canary", true
		case cfg.Upstream.PasswordEnv:
			return "upstream-secret-canary", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if secrets.ClientPassword.Reveal() != "client-secret-canary" || secrets.UpstreamPassword.Reveal() != "upstream-secret-canary" {
		t.Fatal("separate credentials were not resolved")
	}
	formatted := fmt.Sprintf("%+v", secrets)
	if strings.Contains(formatted, "client-secret-canary") || strings.Contains(formatted, "upstream-secret-canary") {
		t.Fatalf("credentials leaked through formatting: %s", formatted)
	}
	if _, err := ResolveSecrets(cfg, func(name string) (string, bool) {
		return "upstream-secret-canary", name == cfg.Upstream.PasswordEnv
	}); err == nil || !strings.Contains(err.Error(), cfg.Server.MySQLClientPasswordEnv) {
		t.Fatalf("missing client credential error = %v", err)
	}
}

// tags: config, secrets
func TestEmptyPasswordRequiresExplicitOptIn(t *testing.T) {
	cfg := Default()
	cfg.Upstream.Enabled = true
	lookup := func(string) (string, bool) { return "", true }
	if _, err := ResolveSecrets(cfg, lookup); err == nil || !strings.Contains(err.Error(), "allow_empty_password") {
		t.Fatalf("empty password error = %v", err)
	}
	cfg.Upstream.AllowEmptyPassword = true
	secrets, err := ResolveSecrets(cfg, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("explicit passwordless resolve: %v", err)
	}
	if secrets.UpstreamPassword.Reveal() != "" {
		t.Fatal("passwordless secret is not empty")
	}
}

// tags: config, secrets
func TestEnvironmentSecretsSupportMountedFilesAndDirectPrecedence(t *testing.T) {
	cfg := Default()
	cfg.Upstream.Enabled = true
	cfg.Upstream.PasswordEnv = "DBA_TEST_MOUNTED_PASSWORD_7B31"
	path := filepath.Join(t.TempDir(), "password")
	writeTestFile(t, path, "mounted-secret\r\n")
	t.Setenv(cfg.Upstream.PasswordEnv+"_FILE", path)

	secrets, err := ResolveEnvironmentSecrets(cfg)
	if err != nil {
		t.Fatalf("resolve mounted secret: %v", err)
	}
	if secrets.UpstreamPassword.Reveal() != "mounted-secret" {
		t.Fatalf("mounted secret = %q", secrets.UpstreamPassword.Reveal())
	}

	t.Setenv(cfg.Upstream.PasswordEnv, "direct-secret")
	secrets, err = ResolveEnvironmentSecrets(cfg)
	if err != nil {
		t.Fatalf("resolve direct secret: %v", err)
	}
	if secrets.UpstreamPassword.Reveal() != "direct-secret" {
		t.Fatal("direct environment secret did not take precedence")
	}
}

// tags: config, secrets
func TestEnvironmentSecretsReportUnreadableFile(t *testing.T) {
	cfg := Default()
	cfg.Upstream.Enabled = true
	cfg.Upstream.PasswordEnv = "DBA_TEST_MISSING_PASSWORD_932A"
	t.Setenv(cfg.Upstream.PasswordEnv+"_FILE", filepath.Join(t.TempDir(), "missing"))
	if _, err := ResolveEnvironmentSecrets(cfg); err == nil || !strings.Contains(err.Error(), "read secret file") {
		t.Fatalf("unreadable file error = %v", err)
	}
}

// tags: config
func TestWriteDefaultRefusesOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accelerator.yaml")
	if err := WriteDefault(path, false); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := WriteDefault(path, false); err == nil {
		t.Fatal("second write unexpectedly succeeded")
	}
	loaded, err := Load(LoadOptions{Path: path, LookupEnv: noEnvironment})
	if err != nil {
		t.Fatalf("generated config invalid: %v", err)
	}
	if loaded.Version != CurrentVersion {
		t.Fatalf("generated version = %d", loaded.Version)
	}
}

// tags: config, testkit
func noEnvironment(string) (string, bool) { return "", false }

// tags: config, testkit
func writeTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// tags: config, network_polling
func TestLowLatencyIsOnUnlessSwitchedOff(t *testing.T) {
	load := func(content string, environment map[string]string) bool {
		t.Helper()
		path := filepath.Join(t.TempDir(), "accelerator.yaml")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(LoadOptions{Path: path, LookupEnv: func(name string) (string, bool) {
			value, ok := environment[name]
			return value, ok
		}})
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Server.LowLatency
	}
	const off = "version: 1\nserver:\n  low_latency: false\n"
	if !load("version: 1\n", nil) || load(off, nil) {
		t.Error("the file is not followed")
	}
	if load("version: 1\n", map[string]string{"DBA_LOW_LATENCY": "false"}) || !load(off, map[string]string{"DBA_LOW_LATENCY": "true"}) {
		t.Error("the environment is not followed")
	}
}
