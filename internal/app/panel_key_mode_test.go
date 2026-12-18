// SPDX-License-Identifier: AGPL-3.0-only

package app

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/donutinit/sqsolve/internal/fsx"
	"github.com/donutinit/sqsolve/internal/pgconf"
)

// K-17: the key of the panel certificate (app/tls/panel.key) is a secret
// like the master key. sqsolve refuses to start with it readable by its
// group or others (SQS-C020 wrapping SQS-C010) and replaces nothing;
// sqsolve doctor and the Health page fail its check with the same text;
// sqsolve-init sets it back to 0600, as it does with the other secrets of
// the app volume. Before sqsolve has written it there is nothing to check.
func TestPanelKeyModeIsChecked(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	a := openApp(t, ctx, cfg)
	defer a.Close()
	if ch, ok := checkMap(Doctor(ctx, a))["Secret panel.key"]; ok {
		t.Fatalf("a check of a panel key that sqsolve has not written yet: %+v", ch)
	}
	if err := a.LoadPanelCert(); err != nil {
		t.Fatal(err)
	}
	key := panelKeyPath(cfg)
	if ch := checkMap(Doctor(ctx, a))["Secret panel.key"]; ch.Status != "ok" || ch.Detail != "present and protected" {
		t.Fatalf("doctor on a key at 0600: %+v", ch)
	}
	served := certOf(t, a).SerialNumber
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	open := "SQS-C010 permissions too open on a secrets file: " + key + " has mode 644 and may have at most 600"
	if err := a.LoadPanelCert(); err == nil || err.Error() != "SQS-C020 panel certificate: "+open {
		t.Fatalf("start with the key at 0644: %v", err)
	}
	if m, _ := filepath.Glob(filepath.Join(filepath.Dir(key), "*.replaced-*")); len(m) != 0 {
		t.Fatalf("a key with a wide mode was set aside: %v", m)
	}
	if certOf(t, a).SerialNumber.Cmp(served) != 0 {
		t.Fatal("a refused start changed the served certificate")
	}
	ch := checkMap(Doctor(ctx, a))["Secret panel.key"]
	if ch.Status != "fail" || ch.Detail != open || ch.Hint != "it must be 0600" {
		t.Fatalf("doctor on a key at 0644: %+v", ch)
	}
	if pub := checkMap(a.ChecksFor(Doctor(ctx, a), "/health", false))["Secret panel.key"]; pub != ch {
		t.Fatalf("the Health page shows another check: %+v", pub)
	}
	if err := Init(cfg, io.Discard); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(key); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("sqsolve-init left the panel key at %v (%v)", st.Mode().Perm(), err)
	}
	if err := a.LoadPanelCert(); err != nil {
		t.Fatalf("start once sqsolve-init set the mode back: %v", err)
	}
	if ch := checkMap(Doctor(ctx, a))["Secret panel.key"]; ch.Status != "ok" {
		t.Fatalf("doctor once sqsolve-init set the mode back: %+v", ch)
	}
}

// K-17: on a volume that does not keep the mode sqsolve asks for, the key
// it has just written is read back: the self-signed one at start stops the
// start (SQS-C020), its renewal fails (SQS-C082) and an uploaded one is not
// put in use (SQS-C101); in the last two the panel goes on serving the
// certificate it had.
func TestPanelKeyIsReadBackAfterItIsWritten(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	a := openApp(t, ctx, cfg)
	defer a.Close()
	if err := a.LoadPanelCert(); err != nil {
		t.Fatal(err)
	}
	served := certOf(t, a).SerialNumber
	key := panelKeyPath(cfg)
	open := "SQS-C010 permissions too open on a secrets file: " + key + " has mode 664 and may have at most 600"
	saved := writePair
	writePair = func(first string, firstData []byte, firstPerm os.FileMode, second string, secondData []byte, secondPerm os.FileMode) error {
		if err := fsx.WritePair(first, firstData, firstPerm, second, secondData, secondPerm); err != nil {
			return err
		}
		return os.Chmod(first, 0o664)
	}
	defer func() { writePair = saved }()

	cp, kp, _ := pgconf.SelfSigned("studio.example", []string{"localhost"}, 400*24*time.Hour)
	err := a.InstallPanelCert(cp, kp)
	if err == nil || err.Error() != "SQS-C101 the certificate was saved but is not in use, because its key can be read by others: "+open+
		`; fix the permissions of the volume (docs/12-deployment.md, "Permissions and ACLs") and restart sqsolve` {
		t.Fatalf("upload on a volume that does not keep the mode: %v", err)
	}
	if certOf(t, a).SerialNumber.Cmp(served) != 0 {
		t.Fatal("an uploaded certificate whose key is not protected is served")
	}

	// The renewal of the self-signed certificate (at start here; the daily
	// check runs the same RenewPanelCert). writeCert keeps the mode.
	writeCert(t, cfg, "sqsolve", 20*24*time.Hour)
	if err := a.LoadPanelCert(); err == nil || !strings.HasPrefix(err.Error(), "SQS-C082 could not renew the panel certificate, which expires on ") ||
		!strings.HasSuffix(err.Error(), ": "+open) {
		t.Fatalf("renewal on a volume that does not keep the mode: %v", err)
	}
	if left := time.Until(certOf(t, a).NotAfter); left > 21*24*time.Hour {
		t.Fatalf("a renewed certificate whose key is not protected is served (%v left)", left)
	}

	// A new self-signed pair at start.
	os.Remove(key)
	os.Remove(panelCertPath(cfg))
	if err := a.LoadPanelCert(); err == nil || err.Error() != "SQS-C020 panel certificate: "+open {
		t.Fatalf("a new pair at start on a volume that does not keep the mode: %v", err)
	}
}
