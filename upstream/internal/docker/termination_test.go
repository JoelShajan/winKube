package docker

import (
	"archive/tar"
	"bytes"
	"strings"
	"testing"
)

func TestMessageArchive(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind byte
		size int
		ok   bool
	}{
		{"message", tar.TypeReg, 0, true}, {"message", tar.TypeReg, 6000, true},
		{"message", tar.TypeReg, 1<<20 + 1, false}, {"other", tar.TypeReg, 8, false},
		{"message", tar.TypeSymlink, 0, false}, {"message", tar.TypeLink, 0, false},
	} {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		header := &tar.Header{Name: tc.name, Typeflag: tc.kind, Mode: 0666, Size: int64(tc.size)}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		data := strings.Repeat("x", tc.size)
		if tc.size >= 4 {
			data = data[:tc.size-4] + "done"
		}
		if _, err := tw.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		result, err := messageFromArchive(&b)
		if (err == nil) != tc.ok || tc.ok && result != data[max(0, len(data)-4096):] {
			t.Error(tc, err)
		}
	}
	if _, err := messageFromArchive(strings.NewReader("invalid")); err == nil {
		t.Fatal("broken archive accepted")
	}
}
