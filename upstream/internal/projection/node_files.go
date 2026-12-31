package projection

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
)

// PrepareNodePath runs in the disconnected volume writer under an exclusive
// root lock. OpenRoot confines all filesystem calls to the node volume.
// FileOrCreate requires an existing parent, as in Kubernetes pkg/volume/hostpath.
func PrepareNodePath(dir string, p NodePath) error {
	if !p.Valid() {
		return errors.New("invalid node path")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := initializeNode(root, p); err != nil {
		return err
	}
	rel := strings.TrimPrefix(p.Path, "/")
	parts := strings.Split(rel, "/")
	for i := range parts[:len(parts)-1] {
		if err := nodeDirectory(root, strings.Join(parts[:i+1], "/"), p.Type == "DirectoryOrCreate"); err != nil {
			return err
		}
	}
	if p.Type == "Directory" || p.Type == "DirectoryOrCreate" {
		return nodeDirectory(root, rel, p.Type == "DirectoryOrCreate")
	}
	info, err := root.Lstat(rel)
	if os.IsNotExist(err) && p.Type == "FileOrCreate" {
		return createNodeFile(root, rel, "")
	}
	if err != nil {
		return err
	}
	if info.Mode().IsRegular() || p.Type == "" && info.IsDir() {
		return nil
	}
	return errors.New("node path is not a regular file or directory")
}

// Initialize the logical node's own identity once. Never import machine
// files or overwrite data written by a previous Pod on this node.
func initializeNode(root *os.Root, p NodePath) error {
	if _, err := netip.ParseAddr(p.Address); err != nil || p.Node == "" || strings.ContainsAny(p.Node, " \n\r\t") {
		return errors.New("invalid node identity")
	}
	if err := nodeDirectory(root, "etc", true); err != nil {
		return err
	}
	// os.Root.Mkdir accepts only permission bits. Set the sticky bit on
	// the new directory separately so users cannot remove each other's files.
	if err := root.Mkdir("tmp", os.ModePerm); err == nil {
		if err := root.Chmod("tmp", os.ModeSticky|os.ModePerm); err != nil {
			return err
		}
	} else if !os.IsExist(err) {
		return err
	}
	for name, contents := range map[string]string{
		"etc/hosts":    fmt.Sprintf("127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\n%s\t%s\n", p.Address, p.Node),
		"etc/hostname": p.Node + "\n",
	} {
		if _, err := root.Lstat(name); os.IsNotExist(err) {
			if err := createNodeFile(root, name, contents); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	return nil
}

func nodeDirectory(root *os.Root, rel string, create bool) error {
	info, err := root.Lstat(rel)
	if os.IsNotExist(err) && create {
		if err := root.Mkdir(rel, 0755); err != nil && !os.IsExist(err) {
			return err
		}
		info, err = root.Lstat(rel)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("node path is not a directory")
	}
	return nil
}

func createNodeFile(root *os.Root, rel, data string) error {
	f, err := root.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString(data)
	return errors.Join(writeErr, f.Close())
}
