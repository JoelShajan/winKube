package docker

import (
	"context"
	"strings"
)

// Docker applies the daemon profile when no override is supplied. Require
// an explicit report of its built-in filter on the same local engine that
// creates the container. Unknown and custom profiles fail closed.
func (d *dockerRuntime) builtinSeccomp(ctx context.Context) bool {
	var info struct{ SecurityOptions []string }
	if err := d.call(ctx, "GET", "/info", nil, &info); err != nil {
		return false
	}
	return hasBuiltinSeccomp(info.SecurityOptions)
}

func hasBuiltinSeccomp(options []string) bool {
	found := false
	for _, entry := range options {
		if entry == "name=seccomp" || strings.HasPrefix(entry, "name=seccomp,") {
			if found || entry != "name=seccomp,profile=builtin" {
				return false
			}
			found = true
		}
	}
	return found
}
