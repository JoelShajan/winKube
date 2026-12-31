package projection

import (
	"path"
	"strings"
)

// NodePath describes a requested object within a logical node filesystem.
// Path is never a Docker bind source or a Windows path.
type NodePath struct {
	Node    string
	Address string
	Path    string
	Type    string
}

// Valid requires a canonical absolute Linux path below the node root.
// Sockets and device nodes have no representation in node storage.
func (p NodePath) Valid() bool {
	if !path.IsAbs(p.Path) || path.Clean(p.Path) != p.Path || !ValidPath(strings.TrimPrefix(p.Path, "/")) || strings.ContainsAny(p.Path, ":\r\n") {
		return false
	}
	switch p.Type {
	case "", "Directory", "DirectoryOrCreate", "File", "FileOrCreate":
		return true
	}
	return false
}
