package codingharness

import (
	"fmt"
	"strings"
	"sync"
)

const defaultMaxStderrBytes = 16 * 1024

// boundedStderr captures at most maxBytes of a subprocess's stderr stream for
// safe classification and byte-count reporting. It never exposes raw stderr
// text in errors or logs, avoiding accidental secret leakage.
type boundedStderr struct {
	mu         sync.Mutex
	maxBytes   int
	buf        []byte
	totalBytes int64
	truncated  bool
}

func newBoundedStderr(maxBytes int) *boundedStderr {
	if maxBytes <= 0 {
		maxBytes = defaultMaxStderrBytes
	}
	return &boundedStderr{maxBytes: maxBytes}
}

func (b *boundedStderr) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(p) == 0 {
		return 0, nil
	}

	b.totalBytes += int64(len(p))

	if len(p) >= b.maxBytes {
		b.buf = append(b.buf[:0], p[len(p)-b.maxBytes:]...)
		b.truncated = true
		return len(p), nil
	}

	overflow := len(b.buf) + len(p) - b.maxBytes
	if overflow > 0 {
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:len(b.buf)-overflow]
		b.truncated = true
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

// Diagnostic returns a safe, classified summary of captured stderr along with
// bounded byte-count metadata. Raw stderr content is never returned.
func (b *boundedStderr) Diagnostic() string {
	b.mu.Lock()
	total := b.totalBytes
	truncated := b.truncated
	lower := strings.ToLower(string(b.buf))
	b.mu.Unlock()

	if total == 0 {
		return ""
	}

	kind := classifyStderr(lower)
	if truncated {
		return fmt.Sprintf("stderr %s (%d bytes, truncated to last %d bytes)", kind, total, b.maxBytes)
	}
	return fmt.Sprintf("stderr %s (%d bytes)", kind, total)
}

func classifyStderr(lower string) string {
	switch {
	case strings.Contains(lower, "not logged in") ||
		strings.Contains(lower, "authentication required") ||
		strings.Contains(lower, "unauthenticated") ||
		strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "invalid api key") ||
		strings.Contains(lower, "missing api key") ||
		strings.Contains(lower, "login required"):
		return "indicates authentication failure"
	case strings.Contains(lower, "command not found") ||
		strings.Contains(lower, "no such file or directory") ||
		strings.Contains(lower, "executable file not found"):
		return "indicates missing executable or file"
	case strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "eacces"):
		return "indicates permission denied"
	case strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "429"):
		return "indicates rate limiting"
	default:
		return "output captured"
	}
}
