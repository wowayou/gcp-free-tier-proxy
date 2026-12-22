package subscription

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRefreshPreservesURLsAndOriginalConfig(t *testing.T) {
	o := preparationFixture(t)
	paths, err := Prepare(o)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	node := c.Accounts[0].Node
	node.Password = strings.Repeat("new-password-", 3)
	writePrivate(t, filepath.Join(o.CredentialsDir, "owner.json"), node)
	output := filepath.Join(filepath.Dir(o.OutputDir), "refresh-candidate")
	refreshed, err := Refresh(c, o.CredentialsDir, output)
	if err != nil || len(refreshed) != 1 {
		t.Fatal("refresh did not create a config-only candidate", err)
	}
	next, err := LoadConfig(refreshed[0])
	if err != nil {
		t.Fatal(err)
	}
	if next.Accounts[0].Node.Password != node.Password || c.Accounts[0].Node.Password == node.Password {
		t.Fatal("refresh did not update the candidate or mutated the original in-memory config")
	}
	for i := range c.Accounts {
		if next.Accounts[i].TokenSHA256 != c.Accounts[i].TokenSHA256 {
			t.Fatal("node refresh unexpectedly changed existing subscription URLs")
		}
	}
	after, err := os.ReadFile(paths[0])
	if err != nil || string(before) != string(after) {
		t.Fatal("refresh modified the installed/source configuration")
	}
	if _, err := Refresh(c, o.CredentialsDir, output); err == nil {
		t.Fatal("refresh reused an existing candidate directory")
	}
}

func TestRefreshMissingOrInvalidNodeFailsBeforeWrites(t *testing.T) {
	o := preparationFixture(t)
	paths, err := Prepare(o)
	if err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(filepath.Dir(o.OutputDir), "missing-node-candidate")
	if err := os.Remove(filepath.Join(o.CredentialsDir, "owner.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := Refresh(c, o.CredentialsDir, output); err == nil {
		t.Fatal("missing export fell back to the old node credential")
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatal("failed refresh created output")
	}
	node := c.Accounts[0].Node
	node.TLS.Insecure = true
	writePrivate(t, filepath.Join(o.CredentialsDir, "owner.json"), node)
	if _, err := Refresh(c, o.CredentialsDir, output); err == nil {
		t.Fatal("unsafe replacement node accepted")
	}
}
