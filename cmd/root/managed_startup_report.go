package root

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

const startupReportName = "startup.status"

var (
	errManagedTeamNotRegular = errors.New("team file is not a regular file")
	yamlErrorPosition        = regexp.MustCompile(`\[(\d{1,8}):(\d{1,8})\] `)
)

// Configuration errors can quote entire YAML documents. Only report fixed reasons and numeric locations.
func managedStartupReason(stage string, err error) string {
	var reason string
	switch {
	case errors.Is(err, os.ErrNotExist):
		reason = "file not found"
	case errors.Is(err, os.ErrPermission):
		reason = "permission denied"
	case errors.Is(err, syscall.ENOSPC):
		reason = "no space left on device"
	case errors.Is(err, syscall.EROFS):
		reason = "read-only filesystem"
	case errors.Is(err, syscall.EADDRINUSE):
		reason = "port already in use"
	case errors.Is(err, errManagedTeamNotRegular):
		reason = errManagedTeamNotRegular.Error()
	case strings.HasPrefix(err.Error(), "cannot exclusively lock shared session directory:"):
		if errors.Is(err, syscall.EWOULDBLOCK) {
			reason = "another process holds the session directory lock"
		} else {
			reason = "filesystem could not lock the session directory"
		}
	case strings.HasPrefix(err.Error(), "managed state directory must be owned and private"):
		reason = "directory must be owned by the API user and have mode 0700"
	case strings.HasPrefix(err.Error(), "managed state file must be owned and private"):
		reason = "file must be owned by the API user and have mode 0600"
	case strings.HasPrefix(err.Error(), "managed API configuration differs"):
		reason = "saved configuration differs; use the original team and startup options or a different state directory"
	case strings.HasSuffix(err.Error(), "at least one agent must be configured (add an entry under 'agents')"):
		reason = "configure at least one agent under agents"
	case stage == "loading the team configuration":
		reason = "check the team file and its referenced configuration"
		if pos := yamlErrorPosition.FindStringSubmatch(err.Error()); pos != nil {
			reason = fmt.Sprintf("invalid configuration at line %s, column %s", pos[1], pos[2])
		}
	default:
		return stage
	}
	return stage + ": " + reason
}

func readManagedStartupFailure(dir string) string {
	f, err := managedOpenPrivate(filepath.Join(dir, startupReportName), os.O_RDONLY)
	if err != nil {
		return ""
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 512))
	if err != nil || len(data) == 512 {
		return ""
	}
	return string(data)
}
