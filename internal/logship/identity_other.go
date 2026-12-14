//go:build !linux

package logship

import (
	"errors"
	"os"
)

func lockReplay(string) (*os.File, error) {
	return nil, errors.New("logship: replay of worker logs requires Linux")
}

func fileIdentity(*os.File) (uint64, uint64, error) {
	return 0, 0, errors.New("logship: replay of worker logs requires Linux")
}
