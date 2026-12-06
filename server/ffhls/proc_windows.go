//go:build windows

package ffhls

import (
	"errors"
	"os"
)

// Windows has no SIGSTOP; ffmpeg simply runs ahead there.
func pauseProc(*os.Process) error  { return errors.New("not supported") }
func resumeProc(*os.Process) error { return nil }

func cpuSeconds(pid int) (float64, bool) { return 0, false }
