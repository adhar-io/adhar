package adharplatform

import (
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Civo drops outbound SMTP (25/465/587), and with the Secret enabled the realm
// still turned email verification on, so every sign-up ended on Keycloak's
// "Failed to send email" (2026-12-16). A mail server the cluster cannot reach is
// now applied with verification OFF and no password reset, and checked again on
// every run.

func TestAnUnreachableMailServerNeverBlocksSignUp(t *testing.T) {
	secret := map[string]string{"enabled": "true", "host": "smtp.example.test", "port": "465", "security": "ssl",
		"from": "noreply@example.test", "username": "mailer", "password": "pw"}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "unreachable"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, log, d := runSMTPBlockIn(t, dir, secret, `reconcile_smtp`)
	if !strings.Contains(log, "probe smtp.example.test:465") {
		t.Errorf("the block never checked whether smtp.example.test:465 accepts connections\n%s", log)
	}
	var first map[string]any
	b, _ := os.ReadFile(filepath.Join(d, "put-1.json"))
	if err := json.Unmarshal(b, &first); err != nil {
		t.Fatalf("realm update: %v\n%s", err, b)
	}
	if first["verifyEmail"] != false {
		t.Errorf("verifyEmail = %v with an unreachable mail server; every sign-up would fail to send its email", first["verifyEmail"])
	}
	if host := dig(first, "smtpServer", "host"); host != "smtp.example.test" {
		t.Errorf("smtpServer.host = %v; the settings must still be applied, so the Console shows them", host)
	}
	if got, _ := os.ReadFile(filepath.Join(d, "put-2.json")); strings.TrimSpace(string(got)) != `{"resetPasswordAllowed":false}` {
		t.Errorf("password reset = %s with an unreachable mail server, want off", got)
	}
	if !strings.Contains(out, "does not accept connections from this cluster") {
		t.Errorf("the run does not say why verification is off:\n%s", out)
	}
	if strings.Contains(out, "pw") {
		t.Error("the password reached the output")
	}
}

// The probe itself, run for real: an open port answers, a closed one does not.
func TestTheSMTPProbeConnectsForReal(t *testing.T) {
	for _, bin := range []string{"bash", "timeout"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	open := l.Addr().(*net.TCPAddr).Port
	l2, _ := net.Listen("tcp", "127.0.0.1:0")
	closed := l2.Addr().(*net.TCPAddr).Port
	l2.Close()
	defer l.Close()
	probe := func(port int) bool {
		script := "set -u\n" + smtpBlock(t) + "\nsmtp_reachable 127.0.0.1 " + strconv.Itoa(port) + "\n"
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(), "SMTP_PROBE_SECONDS=3")
		return cmd.Run() == nil
	}
	if !probe(open) {
		t.Error("the probe says a listening port is unreachable; verification would never come on")
	}
	if probe(closed) {
		t.Error("the probe says a closed port is reachable; sign-up would break on an unreachable server")
	}
}

// The GoDaddy case (2026-12-17): the host was smtp.secureserver.net, the From
// domain's MX — its INCOMING server, which never answers on 465 — while the
// cloud let 465 out to smtpout.secureserver.net all along. The warning blamed
// blocked ports and sent the admin looking for a relay; it must name the MX.
func TestAnUnreachableMXHostIsCalledTheIncomingServer(t *testing.T) {
	secret := map[string]string{"enabled": "true", "host": "SMTP.secureserver.net.", "port": "465", "security": "ssl",
		"from": "admin@adhar.io", "username": "admin@adhar.io", "password": "pw"}
	run := func(mx string) string {
		dir := t.TempDir()
		for name, body := range map[string]string{"unreachable": "", "mx": mx} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		out, log, _ := runSMTPBlockIn(t, dir, secret, `reconcile_smtp`)
		if !strings.Contains(log, "mx adhar.io") {
			t.Errorf("the From domain's MX was never looked up\n%s", log)
		}
		return out
	}

	out := run("mailstore1.secureserver.net\nsmtp.secureserver.net\n")
	if !strings.Contains(out, "is where mail TO adhar.io is delivered (its MX record)") || !strings.Contains(out, "smtpout.secureserver.net") {
		t.Errorf("an unreachable MX host is not named as the incoming server:\n%s", out)
	}
	if strings.Contains(out, "many clouds block outbound") {
		t.Errorf("the MX case still blames blocked ports:\n%s", out)
	}

	out = run("mailstore1.secureserver.net\n")
	if !strings.Contains(out, "does not accept connections from this cluster") || strings.Contains(out, "its MX record") {
		t.Errorf("a host that is not the MX must keep the blocked-port explanation:\n%s", out)
	}
}

// The real MX lookup, under the job's own `set -e -o pipefail`: busybox
// nslookup can print the answer AND exit non-zero (an NXDOMAIN line, a
// timeout), and a pipefail `smtp_mx_hosts | grep -q` would then read a match
// as "not the MX" and fall back to the blocked-port explanation.
func TestTheMXLookupSurvivesAFailingNslookupUnderPipefail(t *testing.T) {
	for _, bin := range []string{"bash", "timeout", "sed", "tr"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	bin := t.TempDir()
	fake := "#!/bin/sh\necho \"$*\" > \"$(dirname \"$0\")/args\"\n" +
		"printf 'Server:\\t\\t10.96.0.10\\nAddress:\\t10.96.0.10:53\\n\\nNon-authoritative answer:\\nadhar.io\\tmail exchanger = 0 SMTP.secureserver.net.\\n\\n** server can'\"'\"'t find adhar.io: NXDOMAIN\\n'\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "nslookup"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "set -e -o pipefail\n" + smtpBlock(t) +
		"\nif smtp_mx_hosts adhar.io | grep -qxF smtp.secureserver.net; then echo MATCH; else echo MISS; fi\n"
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.TrimSpace(string(out)) != "MATCH" {
		t.Errorf("an MX answer from an nslookup that exits non-zero is lost under pipefail: %s", out)
	}
	args, _ := os.ReadFile(filepath.Join(bin, "args"))
	if !strings.Contains(string(args), "adhar.io.") {
		t.Errorf("the MX query is not fully qualified (%q); the pod's search domains would be tried first", args)
	}
}
