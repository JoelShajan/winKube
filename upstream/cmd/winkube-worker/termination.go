package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/JoelShajan/winKube/internal/contract"
	v1 "k8s.io/api/core/v1"
	cri "k8s.io/cri-api/pkg/apis/runtime/v1"
	kubecontainer "k8s.io/kubernetes/pkg/kubelet/container"
)

func validateMessagePath(c v1.Container, f contract.Features) error {
	dest := c.TerminationMessagePath
	if dest == "" {
		return nil
	}
	if !contract.ValidTerminationPath(dest) {
		return errors.New("invalid termination message file")
	}
	if !f.TerminationFile && dest != v1.TerminationMessagePathDefault {
		return capability(false, "custom termination file")
	}
	for _, m := range c.VolumeMounts {
		if m.MountPath == dest || strings.HasPrefix(dest, m.MountPath+"/") || strings.HasPrefix(m.MountPath, dest+"/") {
			return errors.New("termination file overlaps a volume")
		}
	}
	return nil
}

func messageTail(s string, limit int) string {
	if len(s) > limit {
		s = s[len(s)-limit:]
	}
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) > limit {
		s = s[len(s)-limit:]
		for len(s) > 0 && !utf8.RuneStart(s[0]) {
			s = s[1:]
		}
	}
	return s
}

// Read only the terminating attempt. Never surface provider diagnostics or
// hook output in Pod status. Share the Pod limit across all members.
func (w *worker) terminationMessage(ctx context.Context, p *v1.Pod, c v1.Container, state *cri.ContainerStatus) string {
	count := max(1, len(p.Spec.Containers)+len(p.Spec.InitContainers)+len(p.Spec.EphemeralContainers))
	limit := min(kubecontainer.MaxContainerTerminationMessageLength, kubecontainer.MaxPodTerminationMessageLogLength/count)
	if w.backend.Extensions == nil {
		return ""
	}
	if reader, ok := w.backend.Extensions.(contract.TerminationReader); ok && w.backend.Capabilities().TerminationFile {
		if msg := reader.ReadTerminationMessage(ctx, state.Id); msg != "" {
			return messageTail(msg, limit)
		}
	}
	if state.ExitCode == 0 || c.TerminationMessagePolicy != v1.TerminationMessageFallbackToLogsOnError || state.Reason == "ContainerCannotRun" {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	limit = min(limit, kubecontainer.MaxContainerTerminationMessageLogLength)
	var buf []byte
	err := w.backend.Logs(ctx, state.Id, contract.LogOptions{Tail: kubecontainer.MaxContainerTerminationMessageLogLines}, func(r contract.LogRecord) error {
		b := r.Data
		if len(b) > limit {
			b = b[len(b)-limit:]
		}
		buf = append(buf, b...)
		if len(buf) > limit {
			buf = buf[len(buf)-limit:]
		}
		return nil
	})
	if err != nil {
		return ""
	}
	for bytes.Count(bytes.TrimSuffix(buf, []byte{'\n'}), []byte{'\n'}) >= kubecontainer.MaxContainerTerminationMessageLogLines {
		buf = buf[bytes.IndexByte(buf, '\n')+1:]
	}
	return messageTail(string(buf), limit)
}
