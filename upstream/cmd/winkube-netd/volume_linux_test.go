package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/JoelShajan/winKube/internal/projection"
)

func TestAtomicVolumeGeneration(t *testing.T) {
	dir := t.TempDir()
	apply := func(files ...projection.File) error {
		data, err := json.Marshal(files)
		if err != nil {
			return err
		}
		return writePayload(dir, "project", data)
	}
	a := projection.File{Path: "nested/key", Mode: 0640, Data: []byte("old")}
	b := projection.File{Path: "optional", Mode: 0600, Data: []byte("remove")}
	if err := apply(a, b); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, a.Path)
	read := func(want string) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatal("incomplete generation", err)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0640 {
			t.Fatal("wrong file mode", err)
		}
	}
	read("old")
	pinned, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	a.Data = []byte("new")
	if err := apply(a, projection.File{Path: "nested"}); err == nil {
		t.Fatal("conflicting paths accepted")
	}
	read("old")
	if err := apply(a); err != nil {
		t.Fatal(err)
	}
	read("new")
	if _, err := os.Stat(filepath.Join(dir, b.Path)); !os.IsNotExist(err) {
		t.Fatal("stale file", err)
	}
	data, err := io.ReadAll(pinned)
	if err != nil || string(data) != "old" {
		t.Fatal("open file changed", err)
	}
	if err := apply(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("empty generation retained files")
	}
}
