//go:build !windows

package logx

import "os"

func EnableVT(*os.File) bool { return true }
