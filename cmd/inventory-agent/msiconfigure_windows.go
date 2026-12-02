//go:build windows

package main

import (
	"errors"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/go-tangra/go-tangra-inventory/v4/internal/upgrader"
)

func defaultMSIDeps() msiDeps {
	return msiDeps{
		mkdirPrivate: func(dir string) error { return upgrader.OSFS{}.MkdirAll(dir, 0o700) },
		startService: startAgentService,
		recovery:     serviceRecovery,
		now:          time.Now,
	}
}

// startAgentService starts the agent service (installed by the MSI just
// before) unless it is already running.
func startAgentService() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return err
	}
	defer s.Close()
	if st, err := s.Query(); err == nil && (st.State == svc.Running || st.State == svc.StartPending) {
		return nil
	}
	if err := s.Start(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
		return err
	}
	return nil
}

// serviceRecovery restarts the service 10 s and 30 s after a crash (reset
// after a day), like `-service install`.
func serviceRecovery() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		return err
	}
	defer s.Close()
	return s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
		{Type: mgr.NoAction},
	}, 86400)
}
