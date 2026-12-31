package main

import (
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"syscall"

	"github.com/JoelShajan/winKube/internal/projection"
	volumeutil "k8s.io/kubernetes/pkg/volume/util"
)

func init() { volumeTask = updateVolume }

// Only a provider-owned volume is mounted here. The engine passes file
// contents on stdin, never in image layers, command arguments or logs.
func updateVolume(action string) error {
	var payloads []json.RawMessage
	if err := json.NewDecoder(os.Stdin).Decode(&payloads); err != nil {
		return err
	}
	for i, raw := range payloads {
		if err := writePayload("/wk-data/"+strconv.Itoa(i), action, raw); err != nil {
			return err
		}
	}
	return nil
}

func writePayload(dir, action string, raw json.RawMessage) error {
	lock, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	// AtomicWriter requires a single writer, including across worker restarts.
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	if action == "node-path" {
		var request projection.NodePath
		if err := json.Unmarshal(raw, &request); err != nil {
			return err
		}
		return projection.PrepareNodePath(dir, request)
	}
	if action == "directories" {
		var names []string
		if err := json.Unmarshal(raw, &names); err != nil {
			return err
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		defer root.Close()
		// Match pkg/volume/emptydir's root mode. New subdirectories inherit
		// the volume permissions. Root confines traversal to the mount.
		mode := os.FileMode(0777)
		if gid := os.Getegid(); gid != 0 {
			if err := lock.Chown(-1, gid); err != nil {
				return err
			}
			mode |= os.ModeSetgid
		}
		syscall.Umask(0)
		if err := lock.Chmod(mode); err != nil {
			return err
		}
		for _, name := range names {
			if !projection.ValidPath(name) {
				return errors.New("invalid subpath")
			}
			if _, err := root.Stat(name); os.IsNotExist(err) {
				if err := root.MkdirAll(name, 0777); err != nil {
					return err
				}
			} else if err != nil {
				return err
			}
		}
		return nil
	}
	var files []projection.File
	if err := json.Unmarshal(raw, &files); err != nil {
		return err
	}
	if err := projection.Validate(files); err != nil {
		return err
	}
	payload := make(map[string]volumeutil.FileProjection, len(files))
	for _, file := range files {
		payload[file.Path] = volumeutil.FileProjection{Data: file.Data, Mode: int32(file.Mode), FsUser: file.User}
	}
	writer, err := volumeutil.NewAtomicWriter(dir, "projected volume")
	if err != nil {
		return err
	}
	return writer.Write(payload, nil)
}
