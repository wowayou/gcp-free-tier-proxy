// Package subscription serves private, read-only HY2 node subscriptions. It
// never opens the ledger, calls the administrative socket, or manages services.
package subscription

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const maxConfigBytes = 64 << 10

var namePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
var hostPattern = regexp.MustCompile(`^[A-Za-z0-9.-]{1,253}$`)

type NodeTLS struct {
	Enabled    bool   `json:"enabled"`
	ServerName string `json:"server_name"`
	Insecure   bool   `json:"insecure"`
}

type Node struct {
	Type       string  `json:"type"`
	Tag        string  `json:"tag"`
	Server     string  `json:"server"`
	ServerPort int     `json:"server_port"`
	Password   string  `json:"password"`
	TLS        NodeTLS `json:"tls"`
}

type Account struct {
	Name        string `json:"name"`
	TokenSHA256 string `json:"token_sha256"`
	Node        Node   `json:"node"`
}

type Config struct {
	Listen          string    `json:"listen"`
	PublicOrigin    string    `json:"public_origin"`
	Certificate     string    `json:"certificate"`
	Key             string    `json:"key"`
	StatusURL       string    `json:"status_url"`
	StatusUser      string    `json:"status_user"`
	StatusPassword  string    `json:"status_password"`
	GuardFile       string    `json:"guard_status_file,omitempty"`
	GuardPolicyFile string    `json:"guard_policy_file,omitempty"`
	Accounts        []Account `json:"accounts"`
}

func validName(name string) bool {
	return namePattern.MatchString(name) && name != "." && name != ".."
}

func address(addr string) (net.IP, int, error) {
	host, p, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, 0, errors.New("literal IP and explicit TCP port required")
	}
	ip := net.ParseIP(host)
	port, err := strconv.Atoi(p)
	if ip == nil || err != nil || port < 1 || port > 65535 {
		return nil, 0, errors.New("literal IP and explicit TCP port required")
	}
	return ip, port, nil
}

func (c Config) Validate() error {
	_, port, err := address(c.Listen)
	if err != nil {
		return err
	}
	origin, err := url.Parse(c.PublicOrigin)
	if err != nil || origin.Scheme != "https" || origin.User != nil || origin.Host == "" || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" || (origin.Path != "" && origin.Path != "/") || origin.RawPath != "" {
		return errors.New("public_origin must be a bare HTTPS origin, without credentials")
	}
	if net.ParseIP(origin.Hostname()) == nil && !hostPattern.MatchString(origin.Hostname()) {
		return errors.New("invalid subscription hostname")
	}
	originPort := 443
	if origin.Port() != "" {
		originPort, err = strconv.Atoi(origin.Port())
	}
	if err != nil || originPort != port {
		return errors.New("public_origin port must match the subscription listener")
	}
	for _, p := range []string{c.Certificate, c.Key} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return errors.New("absolute, clean certificate and key paths required")
		}
	}
	if c.Certificate == c.Key {
		return errors.New("certificate and key paths must differ")
	}
	if p := c.GuardPolicyFile; p != "" && (c.GuardFile == "" || !filepath.IsAbs(p) || filepath.Clean(p) != p || p == c.GuardFile || p == c.Certificate || p == c.Key) {
		return errors.New("distinct absolute guard policy path required")
	}
	if c.GuardFile != "" && (!filepath.IsAbs(c.GuardFile) || filepath.Clean(c.GuardFile) != c.GuardFile || c.GuardFile == c.Certificate || c.GuardFile == c.Key) {
		return errors.New("distinct absolute guard status path required")
	}
	u, err := url.Parse(c.StatusURL)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "/api/status" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return errors.New("status_url must be the existing loopback HTTP /api/status endpoint")
	}
	ip, _, err := address(u.Host)
	if err != nil || !ip.IsLoopback() {
		return errors.New("status_url must use a literal loopback IP")
	}
	if u.Host == c.Listen {
		return errors.New("subscription and status listeners must differ")
	}
	if !validName(c.StatusUser) || len(c.StatusPassword) < 32 || len(c.StatusPassword) > 256 {
		return errors.New("existing independent page credentials required")
	}
	if len(c.Accounts) < 1 || len(c.Accounts) > 32 {
		return errors.New("explicit subscription accounts required (maximum 32)")
	}
	names, tokens := map[string]bool{}, map[string]bool{}
	for _, a := range c.Accounts {
		hash, err := hex.DecodeString(a.TokenSHA256)
		if !validName(a.Name) || names[a.Name] || err != nil || len(hash) != sha256.Size || strings.ToLower(a.TokenSHA256) != a.TokenSHA256 || tokens[a.TokenSHA256] {
			return errors.New("invalid or duplicate subscription account/token digest")
		}
		if err := a.Node.validate(a.Name); err != nil {
			return err
		}
		names[a.Name], tokens[a.TokenSHA256] = true, true
	}
	return nil
}

func (n Node) validate(name string) error {
	if n.Type != "hysteria2" || n.Tag != "hy2-"+name || n.ServerPort < 1 || n.ServerPort > 65535 || len(n.Password) < 24 || len(n.Password) > 256 {
		return errors.New("matching HY2 node export with a strong credential required")
	}
	if net.ParseIP(n.Server) == nil && !hostPattern.MatchString(n.Server) {
		return errors.New("invalid HY2 server hostname")
	}
	if !n.TLS.Enabled || n.TLS.Insecure || !hostPattern.MatchString(n.TLS.ServerName) || net.ParseIP(n.TLS.ServerName) != nil {
		return errors.New("HY2 TLS verification and a concrete certificate hostname required")
	}
	return nil
}

// Read secret-bearing files without echoing parser errors or their contents.
// The installer account config and subscription runtime config allow 0640.
// Secrets and credential exports must stay private (0600).
func readJSON(path string, target any, groupRead, strict bool) error {
	f, err := os.Open(path)
	if err != nil {
		return errors.New("cannot open required private JSON file")
	}
	defer f.Close()
	st, err := f.Stat()
	forbidden := os.FileMode(0077)
	if groupRead {
		forbidden = 0037
	}
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&forbidden != 0 || st.Size() > maxConfigBytes {
		return errors.New("JSON file must be bounded, regular and privately readable")
	}
	d := json.NewDecoder(io.LimitReader(f, maxConfigBytes+1))
	if strict {
		d.DisallowUnknownFields()
	}
	if d.Decode(target) != nil {
		return errors.New("invalid private JSON file")
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return errors.New("invalid trailing private JSON data")
	}
	return nil
}

func LoadConfig(path string) (Config, error) {
	var c Config
	if err := readJSON(path, &c, true, true); err != nil {
		return c, err
	}
	return c, c.Validate()
}

type PrepareOptions struct {
	AccountConfig  string
	CredentialsDir string
	OutputDir      string
	Names          []string
	Listen         string
	PublicOrigin   string
	Certificate    string
	Key            string
}

// Prepare reads existing private exports locally. It makes no HTTP requests or
// account mutations. It refuses to overwrite any previous preparation directory.
func Prepare(o PrepareOptions) ([]string, error) {
	if !filepath.IsAbs(o.CredentialsDir) || !filepath.IsAbs(o.OutputDir) || filepath.Clean(o.OutputDir) != o.OutputDir {
		return nil, errors.New("absolute credentials and new output directories required")
	}
	var source struct {
		PageListen      string `json:"page_listen"`
		SecretsFile     string `json:"secrets_file"`
		GuardFile       string `json:"guard_status_file"`
		GuardPolicyFile string `json:"guard_policy_file"`
	}
	if err := readJSON(o.AccountConfig, &source, true, false); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(source.SecretsFile) {
		return nil, errors.New("absolute existing secrets path required")
	}
	var secrets struct {
		PageUser     string `json:"page_user"`
		PagePassword string `json:"page_password"`
	}
	if err := readJSON(source.SecretsFile, &secrets, false, false); err != nil {
		return nil, err
	}
	c := Config{Listen: o.Listen, PublicOrigin: strings.TrimSuffix(o.PublicOrigin, "/"), Certificate: o.Certificate, Key: o.Key,
		StatusURL: "http://" + source.PageListen + "/api/status", StatusUser: secrets.PageUser, StatusPassword: secrets.PagePassword, GuardFile: source.GuardFile, GuardPolicyFile: source.GuardPolicyFile}
	tokens := make([]string, len(o.Names))
	for i, name := range o.Names {
		if !validName(name) {
			return nil, errors.New("invalid subscription account name")
		}
		var n Node
		// Older exports may include network:tcp; subscriptions intentionally
		// retain only the HY2 node fields and allow both TCP and UDP.
		if err := readJSON(filepath.Join(o.CredentialsDir, name+".json"), &n, false, false); err != nil {
			return nil, err
		}
		var random [32]byte
		if _, err := rand.Read(random[:]); err != nil {
			return nil, errors.New("subscription token generation failed")
		}
		tokens[i] = base64.RawURLEncoding.EncodeToString(random[:])
		hash := sha256.Sum256([]byte(tokens[i]))
		c.Accounts = append(c.Accounts, Account{Name: name, TokenSHA256: hex.EncodeToString(hash[:]), Node: n})
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return nil, errors.New("subscription configuration encoding failed")
	}
	if len(b) > maxConfigBytes {
		return nil, errors.New("subscription configuration exceeds size limit")
	}
	if err := os.Mkdir(o.OutputDir, 0700); err != nil {
		return nil, errors.New("cannot create new private output directory; never reuse an existing directory")
	}
	paths := []string{filepath.Join(o.OutputDir, "config.json")}
	if err := writeNew(paths[0], append(b, '\n')); err != nil {
		return nil, err
	}
	for i, a := range c.Accounts {
		path := filepath.Join(o.OutputDir, a.Name+".txt")
		base := c.PublicOrigin + "/sub/" + tokens[i]
		text := "Private HY2 subscription URLs (contain account access; do not publish)\n" +
			"Universal Base64 node list: " + base + "\n" +
			"Plain URI list: " + base + "/uri\n" +
			"Clash/Mihomo proxy-provider: " + base + "/clash\n" +
			"sing-box outbounds: " + base + "/sing-box\n" +
			"Node-only feeds; preserve existing routing. Usage headers include conservative adjustments.\n"
		if err := writeNew(path, []byte(text)); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, nil
}

// Refresh copies current node exports into a new candidate configuration while
// preserving subscription token digests/URLs. The operator must separately
// publish it and restart only the subscription process, never accountd or HY2.
func Refresh(c Config, credentialsDir, outputDir string) ([]string, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(credentialsDir) || !filepath.IsAbs(outputDir) || filepath.Clean(outputDir) != outputDir {
		return nil, errors.New("absolute credentials and new output directories required")
	}
	// Do not mutate the caller's account slice while preparing a candidate.
	c.Accounts = append([]Account(nil), c.Accounts...)
	for i := range c.Accounts {
		var n Node
		if err := readJSON(filepath.Join(credentialsDir, c.Accounts[i].Name+".json"), &n, false, false); err != nil {
			return nil, err
		}
		c.Accounts[i].Node = n
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil || len(b) > maxConfigBytes {
		return nil, errors.New("subscription configuration encoding/size invalid")
	}
	if err := os.Mkdir(outputDir, 0700); err != nil {
		return nil, errors.New("cannot create new private output directory; never reuse an existing directory")
	}
	path := filepath.Join(outputDir, "config.json")
	if err := writeNew(path, append(b, '\n')); err != nil {
		return nil, err
	}
	return []string{path}, nil
}

func writeNew(path string, content []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("cannot create private subscription output; inspect partial preparation before retrying")
	}
	_, writeErr := f.Write(content)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		return errors.New("private subscription output incomplete; inspect preparation before retrying")
	}
	return nil
}
