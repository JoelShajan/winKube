package main

import (
	"errors"
	"io"
)

// EOF means the supervisor went away before it granted access. Accept
// only the complete message written by Supervisor::monitor.
func awaitSupervisor(r io.Reader) error {
	const grant = "ready\n"
	var message [len(grant)]byte
	if _, err := io.ReadFull(r, message[:]); err != nil || string(message[:]) != grant {
		return errors.New("supervisor did not authorize worker startup")
	}
	return nil
}
