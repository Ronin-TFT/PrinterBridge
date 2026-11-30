package server

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestMigrateEndpoints(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "printerbridge.db")
	db, err := bolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	old := map[string]any{"id": "p_old", "address": "10.0.0.7", "enabled": true, "last_success_at": seen,
		"slots": []map[string]any{{"id": "s1", "name": "黑色", "last_percent": 5}}}
	b, _ := json.Marshal(old)
	_ = db.Update(func(tx *bolt.Tx) error {
		m, _ := tx.CreateBucketIfNotExists(bMeta)
		_ = m.Put([]byte("schema"), []byte{1})
		p, _ := tx.CreateBucketIfNotExists(bPrinters)
		return p.Put([]byte("p_old"), b)
	})
	db.Close()
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var rec PrinterRecord
	_ = st.View(func(tx *bolt.Tx) error { return getJSON(tx, bPrinters, "p_old", &rec) })
	if rec.Endpoint != (Endpoint{Kind: EndpointNetwork, IP: "10.0.0.7"}) {
		t.Fatalf("旧记录应补上接入方式：%+v", rec.Endpoint)
	}
	if len(rec.Slots) != 1 || !rec.Slots[0].ValueAt.Equal(seen) {
		t.Fatalf("旧余量应补上读取时间（上次成功采集）：%+v", rec.Slots)
	}
	var v []byte
	_ = st.View(func(tx *bolt.Tx) error { v = tx.Bucket(bMeta).Get([]byte("schema")); return nil })
	if v[0] != schemaVersion {
		t.Fatalf("版本应升级为 %d：%v", schemaVersion, v)
	}
}
