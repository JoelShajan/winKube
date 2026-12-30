// Package projection defines the file payload shared by the worker and
// the isolated volume writer. Paths use Linux separators on every host.
package projection

import (
	"errors"
	"io/fs"
	"path"
	"strings"
)

// File is relative to the root of a read-only projection.
type File struct {
	Path string
	Mode int64
	Data []byte
	User *int64
}

// ValidPath reserves the writer's internal generation names and rejects
// ambiguous paths before the provider touches a filesystem.
func ValidPath(name string) bool {
	return fs.ValidPath(name) && name != "." && !strings.HasPrefix(name, "..") && !strings.ContainsAny(name, "\\\x00")
}

// Validate rejects file/directory collisions, independent of input order.
func Validate(files []File) error {
	seen := map[string]bool{}
	for _, f := range files {
		if !ValidPath(f.Path) || seen[f.Path] || f.Mode < 0 || f.Mode > 0777 {
			return errors.New("invalid projected file")
		}
		seen[f.Path] = true
	}
	for _, f := range files {
		for dir := path.Dir(f.Path); dir != "."; dir = path.Dir(dir) {
			if seen[dir] {
				return errors.New("projected file conflicts with a directory")
			}
		}
	}
	return nil
}
