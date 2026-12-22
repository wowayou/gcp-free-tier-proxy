package subscription

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writePrivate(t *testing.T, path string, value any) {
	t.Helper()
	if err := os.WriteFile(path, []byte(encode(t, value)), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestConfigRestrictsOriginsEndpointsNodesAndTokens(t *testing.T) {
	cases := map[string]func(*Config){
		"DNS listener":         func(c *Config) { c.Listen = "localhost:18443" },
		"zero port":            func(c *Config) { c.Listen = "127.0.0.1:0" },
		"plain origin":         func(c *Config) { c.PublicOrigin = "http://rr.example.com:18443" },
		"origin credential":    func(c *Config) { c.PublicOrigin = "https://secret@rr.example.com:18443" },
		"origin query":         func(c *Config) { c.PublicOrigin += "?secret" },
		"origin path":          func(c *Config) { c.PublicOrigin += "/secret" },
		"origin fragment":      func(c *Config) { c.PublicOrigin += "#secret" },
		"port mismatch":        func(c *Config) { c.PublicOrigin = "https://rr.example.com" },
		"public status":        func(c *Config) { c.StatusURL = "http://203.0.113.10:18082/api/status" },
		"DNS status":           func(c *Config) { c.StatusURL = "http://localhost:18082/api/status" },
		"status auth":          func(c *Config) { c.StatusURL = "http://secret@127.0.0.1:18082/api/status" },
		"status query":         func(c *Config) { c.StatusURL += "?action=disable" },
		"admin endpoint":       func(c *Config) { c.StatusURL = "http://127.0.0.1:18082/admin" },
		"auth endpoint":        func(c *Config) { c.StatusURL = "http://127.0.0.1:18082/auth" },
		"recursive endpoint":   func(c *Config) { c.StatusURL = "http://127.0.0.1:18443/api/status" },
		"relative cert":        func(c *Config) { c.Certificate = "cert.pem" },
		"same cert key":        func(c *Config) { c.Key = c.Certificate },
		"weak page password":   func(c *Config) { c.StatusPassword = "short" },
		"no accounts":          func(c *Config) { c.Accounts = nil },
		"duplicate account":    func(c *Config) { c.Accounts[1].Name = c.Accounts[0].Name },
		"duplicate token":      func(c *Config) { c.Accounts[1].TokenSHA256 = c.Accounts[0].TokenSHA256 },
		"invalid token":        func(c *Config) { c.Accounts[0].TokenSHA256 = "secret" },
		"path traversal":       func(c *Config) { c.Accounts[0].Name = "../owner" },
		"wrong node tag":       func(c *Config) { c.Accounts[0].Node.Tag = "hy2-friend" },
		"wrong protocol":       func(c *Config) { c.Accounts[0].Node.Type = "vless" },
		"weak node password":   func(c *Config) { c.Accounts[0].Node.Password = "short" },
		"invalid node address": func(c *Config) { c.Accounts[0].Node.Server = "https://rr.example.com" },
		"TLS disabled":         func(c *Config) { c.Accounts[0].Node.TLS.Enabled = false },
		"TLS insecure":         func(c *Config) { c.Accounts[0].Node.TLS.Insecure = true },
		"wildcard SNI":         func(c *Config) { c.Accounts[0].Node.TLS.ServerName = "*.example.com" },
		"IP SNI":               func(c *Config) { c.Accounts[0].Node.TLS.ServerName = "203.0.113.10" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c, _ := testConfig(t)
			mutate(&c)
			if err := c.Validate(); err == nil {
				t.Fatal("unsafe subscription configuration accepted")
			} else if strings.Contains(err.Error(), c.StatusPassword) || strings.Contains(err.Error(), strings.Repeat("a", 32)) {
				t.Fatal("configuration error echoed credentials")
			}
		})
	}
}

func TestLoadConfigPermissionsSizeStrictJSONAndRedactedErrors(t *testing.T) {
	c, _ := testConfig(t)
	path := filepath.Join(t.TempDir(), "config.json")
	writePrivate(t, path, c)
	if _, err := LoadConfig(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0640); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err != nil {
		t.Fatal("read-only service group config rejected", err)
	}
	for _, mode := range []os.FileMode{0644, 0660} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(path); err == nil {
			t.Fatal("public/group-writable secret file accepted")
		}
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"null", `{ "status_password": "private-secret", "unexpected": 1 }`, encode(t, c) + " {}", strings.Repeat(" ", maxConfigBytes+1)} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(path); err == nil || strings.Contains(err.Error(), "private-secret") {
			t.Fatal("invalid config accepted or parser error echoed input")
		}
	}
}

func preparationFixture(t *testing.T) PrepareOptions {
	t.Helper()
	root := t.TempDir()
	c, _ := testConfig(t)
	secrets := filepath.Join(root, "account-secrets.json")
	writePrivate(t, secrets, map[string]any{"page_user": c.StatusUser, "page_password": c.StatusPassword, "auth_key": "must-not-copy"})
	accountCfg := filepath.Join(root, "account-config.json")
	writePrivate(t, accountCfg, map[string]any{"page_listen": "127.0.0.1:18082", "secrets_file": secrets, "database": "must-not-open"})
	credentials := filepath.Join(root, "credentials")
	if err := os.Mkdir(credentials, 0700); err != nil {
		t.Fatal(err)
	}
	for _, a := range c.Accounts {
		var value map[string]any
		if json.Unmarshal([]byte(encode(t, a.Node)), &value) != nil {
			t.Fatal("fixture encoding failed")
		}
		value["network"] = "tcp"
		writePrivate(t, filepath.Join(credentials, a.Name+".json"), value)
	}
	return PrepareOptions{AccountConfig: accountCfg, CredentialsDir: credentials, OutputDir: filepath.Join(root, "prepared"), Names: []string{"owner", "friend"},
		Listen: c.Listen, PublicOrigin: c.PublicOrigin, Certificate: c.Certificate, Key: c.Key}
}

func TestPrepareCreatesIndependentPrivateURLsWithoutMutations(t *testing.T) {
	o := preparationFixture(t)
	before, err := os.ReadFile(filepath.Join(o.CredentialsDir, "owner.json"))
	if err != nil {
		t.Fatal(err)
	}
	paths, err := Prepare(o)
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 3 {
		t.Fatal("private config and per-account delivery files missing")
	}
	c, err := LoadConfig(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if c.StatusURL != "http://127.0.0.1:18082/api/status" || len(c.Accounts) != 2 {
		t.Fatal("preparation changed the source or account scope")
	}
	for i, a := range c.Accounts {
		b, err := os.ReadFile(paths[i+1])
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), a.Node.Password) || strings.Contains(string(b), c.StatusPassword) || strings.Contains(string(b), c.Accounts[1-i].Name) {
			t.Fatal("delivery file disclosed passwords or another account")
		}
		lines := strings.Split(string(b), "\n")
		base := strings.TrimPrefix(lines[1], "Universal Base64 node list: ")
		token := strings.TrimPrefix(base, c.PublicOrigin+"/sub/")
		raw, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil || len(raw) != 32 || token == a.Node.Password {
			t.Fatal("independent strong subscription token missing")
		}
		h, err := NewHandler(c)
		if err != nil {
			t.Fatal(err)
		}
		// Route authorization succeeds, but the unavailable loopback API must
		// not be contacted here; saturate the subscriber slots instead.
		for j := 0; j < cap(h.slots); j++ {
			h.slots <- struct{}{}
		}
		w := request(h, "GET", "/sub/"+token, nil)
		if w.Code != 503 {
			t.Fatal("generated URL token does not match the saved digest")
		}
	}
	for _, path := range append(paths, o.OutputDir) {
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm()&0077 != 0 {
			t.Fatal("preparation artifact is not private")
		}
	}
	after, err := os.ReadFile(filepath.Join(o.CredentialsDir, "owner.json"))
	if err != nil || string(after) != string(before) {
		t.Fatal("preparation modified an existing node export")
	}
	b, err := os.ReadFile(paths[0])
	if err != nil || strings.Contains(string(b), "must-not-copy") || strings.Contains(string(b), `"network"`) {
		t.Fatal("preparation copied privileged secrets or old TCP-only restriction")
	}
	if _, err := Prepare(o); err == nil {
		t.Fatal("preparation overwrote an existing directory/tokens")
	}
}

func TestPrepareInstallerPermissions(t *testing.T) {
	for _, tc := range []struct {
		file  string
		mode  os.FileMode
		allow bool
	}{
		{"account-config.json", 0640, true},
		{"account-config.json", 0660, false},
		{"account-config.json", 0644, false},
		{"account-secrets.json", 0640, false},
		{"credentials/owner.json", 0640, false},
	} {
		o := preparationFixture(t)
		path := filepath.Join(filepath.Dir(o.AccountConfig), tc.file)
		if err := os.Chmod(path, tc.mode); err != nil {
			t.Fatal(err)
		}
		if _, err := Prepare(o); (err == nil) != tc.allow {
			t.Errorf("%s mode %04o: allow=%v, err=%v", tc.file, tc.mode, tc.allow, err)
		}
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != tc.mode {
			t.Fatal("input permissions changed")
		}
	}
}

func TestPrepareRejectsMissingUnknownOrUnsafeInputsBeforeWriting(t *testing.T) {
	for _, kind := range []string{"no names", "duplicate names", "path traversal", "public page", "weak source", "public export", "missing export", "relative output"} {
		t.Run(kind, func(t *testing.T) {
			o := preparationFixture(t)
			switch kind {
			case "no names":
				o.Names = nil
			case "duplicate names":
				o.Names = []string{"owner", "owner"}
			case "path traversal":
				o.Names = []string{"../owner"}
			case "public page":
				writePrivate(t, o.AccountConfig, map[string]any{"page_listen": "0.0.0.0:18082", "secrets_file": filepath.Join(filepath.Dir(o.AccountConfig), "account-secrets.json")})
			case "weak source":
				writePrivate(t, filepath.Join(filepath.Dir(o.AccountConfig), "account-secrets.json"), map[string]any{"page_user": "usage", "page_password": "short"})
			case "public export":
				if err := os.Chmod(filepath.Join(o.CredentialsDir, "owner.json"), 0644); err != nil {
					t.Fatal(err)
				}
			case "missing export":
				o.Names = []string{"unknown"}
			case "relative output":
				o.OutputDir = "relative"
			}
			if _, err := Prepare(o); err == nil {
				t.Fatal("unsafe preparation inputs accepted")
			}
			if _, err := os.Stat(o.OutputDir); !os.IsNotExist(err) {
				t.Fatal("failed validation left a generated output directory")
			}
		})
	}
}
