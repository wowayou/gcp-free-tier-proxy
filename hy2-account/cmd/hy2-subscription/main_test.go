package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"example.com/gcp-free-tier-proxy/hy2-account/internal/subscription"
)

func privateJSON(t *testing.T, path string, value any) {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil || os.WriteFile(path, b, 0600) != nil {
		t.Fatal("private CLI fixture could not be written")
	}
}

func captureRun(t *testing.T, args []string) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	defer func() { os.Stdout = old }()
	result := run(args)
	w.Close()
	b, err := io.ReadAll(r)
	r.Close()
	if err != nil {
		t.Fatal(err)
	}
	return string(b), result
}

func TestPrepareAndRefreshCLIPrintPathsNotSecrets(t *testing.T) {
	root := t.TempDir()
	accountConfig, secrets := filepath.Join(root, "account.json"), filepath.Join(root, "secrets.json")
	pagePassword, nodePassword := strings.Repeat("p", 43), strings.Repeat("n", 32)
	privateJSON(t, secrets, map[string]any{"page_user": "usage", "page_password": pagePassword})
	privateJSON(t, accountConfig, map[string]any{"page_listen": "127.0.0.1:18082", "secrets_file": secrets})
	credentials := filepath.Join(root, "credentials")
	if err := os.Mkdir(credentials, 0700); err != nil {
		t.Fatal(err)
	}
	node := subscription.Node{Type: "hysteria2", Tag: "hy2-owner", Server: "rr.example.com", ServerPort: 443, Password: nodePassword,
		TLS: subscription.NodeTLS{Enabled: true, ServerName: "rr.example.com"}}
	privateJSON(t, filepath.Join(credentials, "owner.json"), node)
	outputDir := filepath.Join(root, "prepared")
	output, err := captureRun(t, []string{"prepare", "--account-config", accountConfig, "--credentials-dir", credentials, "--name", "owner",
		"--public-origin", "https://rr.example.com:18443", "--output-dir", outputDir})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output, "Private preparation file:") || strings.Contains(output, pagePassword) || strings.Contains(output, nodePassword) || strings.Contains(output, "/sub/") || !strings.Contains(output, "Prepared only") {
		t.Fatal("CLI output leaked credentials/tokens or implied deployment")
	}
	cfgPath := filepath.Join(outputDir, "config.json")
	c, err := subscription.LoadConfig(cfgPath)
	if err != nil || c.Listen != "127.0.0.1:18443" {
		t.Fatal("preparation default was not loopback-only")
	}
	node.Password = strings.Repeat("updated-", 4)
	privateJSON(t, filepath.Join(credentials, "owner.json"), node)
	candidate := filepath.Join(root, "refresh")
	output, err = captureRun(t, []string{"refresh", "--config", cfgPath, "--credentials-dir", credentials, "--output-dir", candidate})
	if err != nil || !strings.Contains(output, "subscription URLs preserved") || strings.Contains(output, node.Password) || strings.Contains(output, pagePassword) {
		t.Fatal("refresh CLI leaked credentials or failed to preserve URLs")
	}
	next, err := subscription.LoadConfig(filepath.Join(candidate, "config.json"))
	if err != nil || next.Accounts[0].TokenSHA256 != c.Accounts[0].TokenSHA256 || next.Accounts[0].Node.Password != node.Password {
		t.Fatal("refresh CLI did not preserve the URL/update the node")
	}
}

func TestUsageUnexpectedArgumentsAndPublicServeFailClosed(t *testing.T) {
	for _, args := range [][]string{nil, {"unknown"}, {"prepare", "unexpected"}, {"refresh", "unexpected"}, {"check", "unexpected"}, {"serve", "unexpected"}} {
		if _, err := captureRun(t, args); err == nil {
			t.Fatal("invalid CLI invocation accepted")
		}
	}
	root := t.TempDir()
	path := filepath.Join(root, "config.json")
	privateJSON(t, path, subscription.Config{Listen: "0.0.0.0:18443", PublicOrigin: "https://rr.example.com:18443", Certificate: filepath.Join(root, "cert.pem"), Key: filepath.Join(root, "key.pem"),
		StatusURL: "http://127.0.0.1:18082/api/status", StatusUser: "usage", StatusPassword: strings.Repeat("p", 43),
		Accounts: []subscription.Account{{Name: "owner", TokenSHA256: strings.Repeat("a", 64), Node: subscription.Node{Type: "hysteria2", Tag: "hy2-owner", Server: "rr.example.com", ServerPort: 443,
			Password: strings.Repeat("n", 32), TLS: subscription.NodeTLS{Enabled: true, ServerName: "rr.example.com"}}}}})
	if _, err := captureRun(t, []string{"serve", "--config", path}); err == nil || !strings.Contains(err.Error(), "--allow-public-listen") {
		t.Fatal("CLI did not require public-listen authorization before binding")
	}
	if _, err := captureRun(t, []string{"check", "--config", path}); err == nil || strings.Contains(err.Error(), strings.Repeat("n", 32)) {
		t.Fatal("offline TLS check failed to reject absent certificates/redact errors")
	}
}
