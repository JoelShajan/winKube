package main

import (
	"context"
	"io"
	"net"
	"time"
)

// Runtime is the boundary between Pod reconciliation and a local backend.
// An adapter owns only instances belonging to this cluster. Keys are Pod UIDs.
type Runtime interface {
	Check(context.Context) error
	List(context.Context) (map[string]Instance, error)
	Start(context.Context, Workload) error
	Remove(context.Context, Instance) error
	Logs(context.Context, Instance, LogOptions, io.Writer) error
	Dial(context.Context, Instance, int32) (net.Conn, error)
}

type Workload struct {
	UID, Image string
	Attempt    int32
}

type Instance struct {
	UID, ID, ImageID string
	Running          bool
	Attempt          int32
	Started          time.Time
	Address          string
}

type LogOptions struct {
	Follow, Timestamps bool
	Tail               string
	Since              int64
}
