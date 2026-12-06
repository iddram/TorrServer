//go:build windows

package ffhls

import (
	"errors"
	"os"
)

// Windows has no SIGSTOP; ffmpeg simply runs ahead there.
func pauseProc(*os.Process) error  { return errors.New("not supported") }
func resumeProc(*os.Process) error { return nil }
