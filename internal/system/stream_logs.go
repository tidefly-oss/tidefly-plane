package system

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"strings"

	"github.com/tidefly-oss/tidefly-plane/internal/infra/runtime"
)

// streamContainerLogs streams log lines from a container as strings.
func (h *Handler) streamContainerLogs(ctx context.Context, containerName string, tail int) (<-chan string, error) {
	tailStr := "50"
	if tail > 0 {
		tailStr = fmt.Sprintf("%d", tail)
	}

	rc, err := h.runtime.ContainerLogs(ctx, containerName, runtime.LogOptions{
		Follow:     true,
		Tail:       tailStr,
		Timestamps: false,
	})
	if err != nil {
		return nil, err
	}

	ch := make(chan string, 64)
	go func() {
		defer close(ch)
		defer func() { _ = rc.Close() }()

		hdr := make([]byte, 8)
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			if _, err := io.ReadFull(rc, hdr); err != nil {
				return
			}
			size := binary.BigEndian.Uint32(hdr[4:])
			if size == 0 {
				continue
			}
			buf := make([]byte, size)
			if _, err := io.ReadFull(rc, buf); err != nil {
				return
			}
			scanner := bufio.NewScanner(strings.NewReader(string(buf)))
			for scanner.Scan() {
				line := strings.TrimSpace(scanner.Text())
				if line == "" {
					continue
				}
				select {
				case ch <- line:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return ch, nil
}
