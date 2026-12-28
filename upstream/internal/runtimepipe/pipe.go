// Package runtimepipe connects runtime clients to local Windows named pipes.
// The client checks each open handle before it sends configuration or credentials.
package runtimepipe

import (
	"context"
	"errors"
	"net"
	"regexp"
	"strings"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const prefix = `\\.\pipe\`

var validName = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9_.-]{0,239}$`)

// Path converts the local CRI and Docker endpoint forms to a Windows path.
func Path(endpoint string) (string, error) {
	name, ok := strings.CutPrefix(endpoint, "npipe://./pipe/")
	if !ok {
		name, ok = strings.CutPrefix(endpoint, "npipe:////./pipe/")
	}
	if !ok || !validName.MatchString(name) {
		return "", errors.New("expected a local npipe://./pipe/NAME endpoint")
	}
	return prefix + name, nil
}

// Dial opens a path returned by Path. The caller must close a successful
// connection. Each reconnect checks the new handle, even for the same path.
func Dial(ctx context.Context, path string) (net.Conn, error) {
	name, ok := strings.CutPrefix(path, prefix)
	if !ok || !validName.MatchString(name) {
		return nil, errors.New("invalid local runtime pipe")
	}
	// Read access includes READ_CONTROL for the owner check. FILE_WRITE_DATA
	// avoids requesting the pipe instance creation right in GENERIC_WRITE.
	const access = windows.GENERIC_READ | windows.FILE_WRITE_DATA
	conn, err := winio.DialPipeAccessImpLevel(ctx, path, access, winio.PipeImpLevelAnonymous)
	if err != nil {
		return nil, err
	}
	if err := verify(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func verify(conn net.Conn) error {
	handle, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return errors.New("pipe handle unavailable")
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(handle.Fd()), windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	if !trusted(owner, user.User.Sid) {
		return errors.New("untrusted runtime pipe owner")
	}
	return nil
}

func trusted(owner, user *windows.SID) bool {
	return owner != nil && (owner.Equals(user) || owner.IsWellKnown(windows.WinLocalSystemSid) || owner.IsWellKnown(windows.WinBuiltinAdministratorsSid))
}
