package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/JoelShajan/winKube/internal/contract"
)

var errLimit = errors.New("log byte limit reached")

type logQuery struct {
	contract.LogOptions
	previous, timestamps bool
	limit                int64
	stream               string
}

func parseLogs(q url.Values, now time.Time) (logQuery, error) {
	opt := logQuery{LogOptions: contract.LogOptions{Tail: -1}, limit: -1, stream: q.Get("stream")}
	if opt.stream != "" && opt.stream != "All" && opt.stream != "Stdout" && opt.stream != "Stderr" {
		return opt, errors.New("invalid log stream")
	}
	for k, p := range map[string]*bool{"follow": &opt.Follow, "previous": &opt.previous, "timestamps": &opt.timestamps} {
		if q.Has(k) {
			b, err := strconv.ParseBool(q.Get(k))
			if err != nil {
				return opt, err
			}
			*p = b
		}
	}
	for k, p := range map[string]*int64{"tailLines": &opt.Tail, "limitBytes": &opt.limit} {
		if q.Has(k) {
			v, err := strconv.ParseInt(q.Get(k), 10, 64)
			if err != nil || v < 0 {
				return opt, errors.New("invalid log count")
			}
			*p = v
		}
	}
	if q.Has("sinceSeconds") {
		seconds, err := strconv.ParseInt(q.Get("sinceSeconds"), 10, 64)
		if err != nil || seconds < 0 || q.Has("sinceTime") {
			return opt, errors.New("invalid time range")
		}
		opt.Since = time.Unix(max(int64(0), now.Unix()-seconds), int64(now.Nanosecond()))
	}
	if q.Has("sinceTime") {
		var err error
		opt.Since, err = time.Parse(time.RFC3339Nano, q.Get("sinceTime"))
		if err != nil {
			return opt, err
		}
	}
	return opt, nil
}

// Apply limits after timestamp formatting, across both streams. Return a
// sentinel at the exact boundary so even a quiet follow request can finish.
func (o logQuery) sink(out io.Writer) contract.LogSink {
	remaining := o.limit
	partial := map[string]bool{}
	write := func(b []byte) error {
		if remaining >= 0 && int64(len(b)) > remaining {
			b = b[:remaining]
		}
		n, err := out.Write(b)
		if err != nil {
			return err
		}
		if n != len(b) {
			return io.ErrShortWrite
		}
		if remaining >= 0 {
			remaining -= int64(n)
		}
		if remaining == 0 {
			return errLimit
		}
		return nil
	}
	return func(r contract.LogRecord) error {
		if r.Time.Before(o.Since) || (o.stream == "Stdout" && r.Stream != "stdout") || (o.stream == "Stderr" && r.Stream != "stderr") {
			return nil
		}
		if o.timestamps && !partial[r.Stream] {
			if err := write(r.Time.UTC().AppendFormat(nil, time.RFC3339Nano)); err != nil {
				return err
			}
			if err := write([]byte(" ")); err != nil {
				return err
			}
		}
		partial[r.Stream] = len(r.Data) > 0 && r.Data[len(r.Data)-1] != '\n'
		if err := write(r.Data); err != nil {
			return err
		}
		if f, ok := out.(http.Flusher); ok {
			f.Flush()
		}
		return nil
	}
}

func (w *worker) logs(out http.ResponseWriter, req *http.Request) {
	r, ok := w.lookup(req)
	if !ok || r.container != req.PathValue("container") {
		http.NotFound(out, req)
		return
	}
	w.serveLogs(out, req, r)
}

// Count writes after filtering. A provider can return many records before
// any one of them reaches the response.
type logResponse struct {
	http.ResponseWriter
	wrote bool
}

func (out *logResponse) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, err := out.ResponseWriter.Write(p)
	out.wrote = out.wrote || n > 0
	return n, err
}

func (out *logResponse) Flush() {
	if f, ok := out.ResponseWriter.(http.Flusher); ok && out.wrote {
		f.Flush()
	}
}

func (w *worker) serveLogs(out http.ResponseWriter, req *http.Request, r route) {
	opt, err := parseLogs(req.URL.Query(), time.Now())
	if err != nil {
		http.Error(out, "invalid container log options", 400)
		return
	}
	out.Header().Set("Content-Type", "text/plain")
	if opt.previous && r.previous == "" {
		http.Error(out, "previous container instance unavailable", 400)
		return
	}
	if opt.limit == 0 {
		return
	}
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	response := &logResponse{ResponseWriter: out}
	emit := opt.sink(response)
	switch {
	case opt.previous && r.previous != w.engine+"://"+r.id:
		err = w.history.read(ctx, r, opt.Tail, emit)
	case r.id == "":
		err = errNoHistory
	default:
		if opt.previous {
			opt.Follow = false
		}
		err = w.backend.Logs(ctx, r.id, opt.LogOptions, emit)
		// The old instance can disappear between authorization and open.
		// Recheck identity and never replay a partially delivered stream.
		if opt.previous && err != nil && !response.wrote && ctx.Err() == nil && w.history.available(r) {
			key := req.PathValue("namespace") + "/" + req.PathValue("pod") + "/" + r.container
			if archived, ok := w.confirmPrevious(key, r); ok {
				err = w.history.read(ctx, archived, opt.Tail, opt.sink(response))
			}
		}
	}
	if err == nil || errors.Is(err, errLimit) || ctx.Err() != nil || response.wrote {
		return
	}
	if errors.Is(err, errNoHistory) {
		http.Error(out, "container log unavailable", 400)
		return
	}
	http.Error(out, "container log unavailable", 502)
}
