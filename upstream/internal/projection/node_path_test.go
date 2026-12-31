package projection

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNodePathTypes(t *testing.T) {
	root := t.TempDir()
	request := NodePath{Node: "local", Address: "10.0.0.1"}
	for _, tc := range []struct {
		path, kind string
		ok         bool
	}{
		{"/etc/hosts", "File", true},
		{"/tmp/missing/file", "FileOrCreate", false},
		{"/tmp/missing", "Directory", false},
		{"/tmp/missing", "DirectoryOrCreate", true},
		{"/tmp/missing", "FileOrCreate", false},
		{"/tmp/missing/file", "FileOrCreate", true},
		{"/tmp/missing/file", "DirectoryOrCreate", false},
		{"/tmp/missing/file", "", true},
		{"/tmp/missing/file", "Socket", false},
	} {
		request.Path, request.Type = tc.path, tc.kind
		if err := PrepareNodePath(root, request); (err == nil) != tc.ok {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
	file := filepath.Join(root, "tmp", "missing", "file")
	if err := os.WriteFile(file, []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	request.Type = "FileOrCreate"
	if err := PrepareNodePath(root, request); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "keep" {
		t.Fatal("existing data overwritten", err)
	}
}

func TestNodePathBoundary(t *testing.T) {
	for _, name := range []string{"", "/", "relative", "//server/share", "/a/../b", "/a//b", "/a/./b", "/a/", "C:/tmp", "/C:/tmp", "/a\\b", "/a\x00b"} {
		if (NodePath{Path: name, Type: "Directory"}).Valid() {
			t.Fatal("accepted invalid path", name)
		}
	}
}

func TestNodePathRejectsLink(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "link")); err != nil {
		t.Skip("symlinks unavailable on this host", err)
	}
	if err := PrepareNodePath(dir, NodePath{Node: "local", Address: "10.0.0.1", Path: "/link/data", Type: "DirectoryOrCreate"}); err == nil {
		t.Fatal("followed directory link")
	}
}
