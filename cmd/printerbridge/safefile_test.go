package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCreateOutputRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "out.snmprec")
	if err := os.Symlink(victim, link); err != nil {
		t.Skip(err)
	}
	if err := writeOutput(link, []byte("x")); err == nil {
		t.Fatal("wrote through symlink")
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatal("victim truncated")
	}
	p := filepath.Join(dir, "plain.json")
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeOutput(p, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("perm %o", fi.Mode().Perm())
	}
}

func TestCreateOutputRefusesHardLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip()
	}
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out.json")
	if err := os.Link(victim, out); err != nil {
		t.Skip(err)
	}
	if err := writeOutput(out, []byte("x")); err == nil {
		t.Fatal("wrote through hard link")
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatal("victim truncated")
	}
}
