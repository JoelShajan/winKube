package docker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/url"
)

// Match a synchronous command to one immutable runtime attempt. Keep the
// argument boundaries in the digest without retaining command text.
type execKey struct {
	container string
	command   [32]byte
}

type execSlot struct {
	done chan struct{}
	id   string
}

type execState struct {
	ID, ContainerID string
	Running         *bool
	ExitCode        *int
}

func (state execState) exited(id, container string) bool {
	return state.ID == id && state.ContainerID == container &&
		state.Running != nil && !*state.Running && state.ExitCode != nil
}

// Only the holder touches id. Waiters observe the handoff through done.
// Interactive exec and network relays use separate sessions.
func (d *dockerRuntime) reserveExec(ctx context.Context, container string, command []string) (execKey, *execSlot, error) {
	data, err := json.Marshal(command)
	if err != nil {
		return execKey{}, nil, err
	}
	key := execKey{container, sha256.Sum256(data)}
	for {
		d.mu.Lock()
		if d.owned[container] == "" {
			d.mu.Unlock()
			return key, nil, errors.New("unknown container")
		}
		if d.execs == nil {
			d.execs = make(map[execKey]*execSlot)
		}
		slot := d.execs[key]
		if slot == nil {
			slot = &execSlot{}
			d.execs[key] = slot
		}
		wait := slot.done
		if wait == nil {
			slot.done = make(chan struct{})
			d.mu.Unlock()
			return key, slot, nil
		}
		d.mu.Unlock()
		select {
		case <-ctx.Done():
			return key, nil, ctx.Err()
		case <-wait:
		}
	}
}

func (d *dockerRuntime) releaseExec(key execKey, slot *execSlot) {
	d.mu.Lock()
	defer d.mu.Unlock()
	close(slot.done)
	slot.done = nil
	if slot.id == "" && d.execs[key] == slot {
		delete(d.execs, key)
	}
}

// Closing a Docker exec stream does not stop the process. A timed-out
// invocation remains a failed check until Docker confirms exit or removal.
// Inspect on demand so no polling goroutine outlives the container.
func (d *dockerRuntime) checkPreviousExec(ctx context.Context, key execKey, slot *execSlot) error {
	if slot.id == "" {
		return nil
	}
	var state execState
	err := d.call(ctx, "GET", "/exec/"+url.PathEscape(slot.id)+"/json", nil, &state)
	if err != nil && !errors.Is(err, errMissing) {
		return err
	}
	if err == nil && !state.exited(slot.id, key.container) {
		return errors.New("previous exec has no confirmed exit")
	}
	slot.id = ""
	return nil
}
