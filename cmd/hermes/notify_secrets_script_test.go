// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/notify"
)

// runSecretsScript runs deploy/notify-secrets.sh in a temp home with the given credential files and returns its output.
func runSecretsScript(t *testing.T, ntfyEnv, mqttOpts string, args ...string) (home, out string, err error) {
	t.Helper()
	if _, lerr := exec.LookPath("bash"); lerr != nil {
		t.Skip("no bash")
	}
	home = t.TempDir()
	os.MkdirAll(filepath.Join(home, "docker/failover"), 0o755)
	if ntfyEnv != "" {
		os.WriteFile(filepath.Join(home, "docker/ntfy.env"), []byte(ntfyEnv), 0o600)
	}
	if mqttOpts != "" {
		os.WriteFile(filepath.Join(home, "docker/failover/mqtt.opts"), []byte(mqttOpts), 0o600)
	}
	cmd := exec.Command("bash", append([]string{filepath.Join("..", "..", "deploy", "notify-secrets.sh")}, args...)...)
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	b, err := cmd.CombinedOutput()
	return home, string(b), err
}

func TestTheSecretsScriptMakesTheFileFromTheBashCredentialsAndPrintsNoValue(t *testing.T) {
	home, out, err := runSecretsScript(t, "NTFY_URL=https://ntfy.example.org\nNTFY_TOPIC=alerts\nNTFY_TOKEN=tk_the_ntfy_token_1\n", "-h 100.64.0.9\n-p 1883\n-u failover\n-P the-mqtt-pass-2\n")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, secret := range []string{"tk_the_ntfy_token_1", "the-mqtt-pass-2"} {
		if strings.Contains(out, secret) {
			t.Errorf("the output carries a secret: %s", out)
		}
	}
	for _, want := range []string{"found ntfy-token", "found mqtt-password", "wrote ", "mode 600"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	path := filepath.Join(home, ".config/hermes/notify-secrets.yaml")
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", st, err)
	}
	s, err := notify.LoadSecrets(path) // the file is what the real loader reads
	if err != nil || s.Notifiers["ntfy-token"] != "tk_the_ntfy_token_1" || s.Notifiers["mqtt-password"] != "the-mqtt-pass-2" {
		t.Errorf("%+v %v", s, err)
	}
}

func TestTheSecretsScriptHandlesQuotesCarriageReturnsAndOddCharacters(t *testing.T) {
	home, out, err := runSecretsScript(t, "export NTFY_TOKEN=\"tk_with'quote#and: colon\"\r\nNTFY_TOPIC=x\r\n", "-u failover -P p@ss'w#rd:1 -p 1883\n")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	s, err := notify.LoadSecrets(filepath.Join(home, ".config/hermes/notify-secrets.yaml"))
	if err != nil || s.Notifiers["ntfy-token"] != "tk_with'quote#and: colon" || s.Notifiers["mqtt-password"] != "p@ss'w#rd:1" {
		t.Errorf("%+v %v", s, err)
	}
}

func TestTheSecretsScriptWritesWhatItFindsAndSaysWhatIsMissing(t *testing.T) {
	home, out, err := runSecretsScript(t, "NTFY_TOKEN=tk_only_the_ntfy_one\n", "")
	if err != nil || !strings.Contains(out, "missing mqtt-password") {
		t.Fatalf("%v\n%s", err, out)
	}
	s, _ := notify.LoadSecrets(filepath.Join(home, ".config/hermes/notify-secrets.yaml"))
	if s == nil || s.Notifiers["ntfy-token"] == "" || len(s.Notifiers) != 1 {
		t.Errorf("%+v", s)
	}
	// a host with neither credential file has nothing to write
	home, out, err = runSecretsScript(t, "", "")
	if err == nil || !strings.Contains(out, "neither credential file") {
		t.Errorf("%v\n%s", err, out)
	}
	if _, serr := os.Stat(filepath.Join(home, ".config/hermes/notify-secrets.yaml")); serr == nil {
		t.Error("nothing is written")
	}
	// an env file with no token is not a credential
	if _, out, err = runSecretsScript(t, "NTFY_URL=https://x\n", ""); err == nil || !strings.Contains(out, "missing ntfy-token") {
		t.Errorf("%v\n%s", err, out)
	}
}

func TestTheSecretsScriptNeverReplacesAFileUnlessAskedAndCheckWritesNothing(t *testing.T) {
	home, _, err := runSecretsScript(t, "NTFY_TOKEN=tk_first_token_value\n", "")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".config/hermes/notify-secrets.yaml")
	run := func(args ...string) (string, error) {
		cmd := exec.Command("bash", append([]string{filepath.Join("..", "..", "deploy", "notify-secrets.sh")}, args...)...)
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	os.WriteFile(filepath.Join(home, "docker/ntfy.env"), []byte("NTFY_TOKEN=tk_second_token_value\n"), 0o600)
	if out, err := run(); err == nil || !strings.Contains(out, "--force") {
		t.Errorf("an existing file is not replaced: %v %s", err, out)
	}
	if s, _ := notify.LoadSecrets(path); s.Notifiers["ntfy-token"] != "tk_first_token_value" {
		t.Errorf("%+v", s)
	}
	if out, err := run("--check"); err != nil || !strings.Contains(out, "exists") || strings.Contains(out, "tk_") {
		t.Errorf("%v %s", err, out)
	}
	if s, _ := notify.LoadSecrets(path); s.Notifiers["ntfy-token"] != "tk_first_token_value" {
		t.Error("--check wrote")
	}
	if out, err := run("--force"); err != nil || !strings.Contains(out, "wrote") {
		t.Fatalf("%v %s", err, out)
	}
	if s, _ := notify.LoadSecrets(path); s.Notifiers["ntfy-token"] != "tk_second_token_value" {
		t.Errorf("--force replaces: %+v", s)
	}
	if entries, _ := filepath.Glob(path + ".*"); len(entries) != 0 {
		t.Errorf("no temporary file is left: %v", entries)
	}
	if _, err := run("--nope"); err == nil {
		t.Error("an unknown option")
	}
}
