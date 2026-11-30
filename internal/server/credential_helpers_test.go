package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	bolt "go.etcd.io/bbolt"
)

// p1App 返回一个清空了凭据与绑定的应用（新安装会把默认 public community 迁移为默认绑定）。
func p1App(t *testing.T, opts ...testOpt) *App {
	t.Helper()
	a := newTestApp(t, opts...)
	if _, err := a.policyWrite(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bCreds, bBindings} {
			if err := tx.DeleteBucket(b); err != nil {
				return err
			}
			if _, err := tx.CreateBucket(b); err != nil {
				return err
			}
		}
		return bumpBindingsRev(tx)
	}); err != nil {
		t.Fatal(err)
	}
	return a
}

func mkCred(t *testing.T, a *App, c Credential, secrets map[string]string) Credential {
	t.Helper()
	if c.ID == "" {
		c.ID = newID("cred")
	}
	c.Enabled, c.Revision = true, 1
	ops := map[string]SecretOp{}
	for f, v := range secrets {
		ops[f] = SecretOp{Op: "replace", Value: v}
	}
	if err := validateCredential(&c); err != nil {
		t.Fatal(err)
	}
	if err := a.applySecretOps(&c, ops); err != nil {
		t.Fatal(err)
	}
	if _, err := a.policyWrite(func(tx *bolt.Tx) error { return putJSON(tx, bCreds, c.ID, c) }); err != nil {
		t.Fatal(err)
	}
	return c
}

func mkBinding(t *testing.T, a *App, b Binding) (Binding, error) {
	t.Helper()
	b.ID, b.Enabled, b.Revision = newID("bind"), true, 1
	_, err := a.policyWrite(func(tx *bolt.Tx) error {
		if err := validateBinding(tx, &b); err != nil {
			return err
		}
		if err := putJSON(tx, bBindings, b.ID, b); err != nil {
			return err
		}
		return bumpBindingsRev(tx)
	})
	return b, err
}

func resolve(t *testing.T, a *App, proto, printerID string, ip string) Resolution {
	t.Helper()
	var res Resolution
	err := a.st.View(func(tx *bolt.Tx) error {
		var rec *PrinterRecord
		if printerID != "" {
			var p PrinterRecord
			if err := getJSON(tx, bPrinters, printerID, &p); err != nil {
				return err
			}
			rec = &p
		}
		var err error
		res, err = resolveCred(tx, proto, rec, netip.MustParseAddr(ip))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func ackIdentity(t *testing.T, a *App, printerID string) {
	t.Helper()
	if _, err := a.policyWrite(func(tx *bolt.Tx) error {
		ai, err := getAuthIdentity(tx, printerID)
		if err != nil {
			return err
		}
		ai.AckUnverified, ai.AckBy = true, "test"
		ai.Revision++
		return putJSON(tx, bAuthID, printerID, ai)
	}); err != nil {
		t.Fatal(err)
	}
}

// ewsSetup: 一台已确认身份的打印机 + 一个 http_basic 凭据（可锁定）+ 指定打印机的绑定。
func ewsSetup(t *testing.T, a *App) (string, Credential) {
	t.Helper()
	id, _ := addPrinter(t, a)
	c := mkCred(t, a, Credential{Name: "ews", Kind: CredHTTPBasic, Username: "admin"}, map[string]string{"password": "ews-secret-1"})
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoEWS, Selector: SelPrinter, PrinterID: id, CredentialID: c.ID}); err != nil {
		t.Fatal(err)
	}
	ackIdentity(t, a, id)
	return id, c
}

func blockCode(err error) string {
	var b *gateBlock
	if errors.As(err, &b) {
		return b.Code
	}
	return ""
}

func u64s(v uint64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func serve(h http.Handler, method, path string) int {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(method, path, nil))
	return rr.Code
}
