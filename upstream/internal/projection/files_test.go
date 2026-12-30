package projection

import "testing"

func TestFilePaths(t *testing.T) {
	for _, path := range []string{"", ".", "..", "../out", "..data", "/abs", "a//b", "a/../b", "a/./b", "a\\b", "a\x00b"} {
		if ValidPath(path) {
			t.Errorf("invalid path accepted %q", path)
		}
	}
	if err := Validate([]File{{Path: ".config"}, {Path: "a/b"}}); err != nil {
		t.Fatal(err)
	}
	for _, files := range [][]File{{{Path: "a"}, {Path: "a/b"}}, {{Path: "a/b"}, {Path: "a"}}, {{Path: "a"}, {Path: "a"}}, {{Path: "a", Mode: 01000}}} {
		if Validate(files) == nil {
			t.Fatal("invalid payload accepted", files)
		}
	}
}
