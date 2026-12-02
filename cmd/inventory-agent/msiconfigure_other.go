//go:build !windows

package main

import (
	"errors"
	"time"

	"github.com/go-tangra/go-tangra-inventory/v4/internal/upgrader"
)

func defaultMSIDeps() msiDeps {
	return msiDeps{
		mkdirPrivate: func(dir string) error { return upgrader.OSFS{}.MkdirAll(dir, 0o700) },
		startService: func() error { return errors.New("the MSI install exists only on Windows") },
		recovery:     func() error { return nil },
		now:          time.Now,
	}
}

func stopProcessesUnder(string) {}
