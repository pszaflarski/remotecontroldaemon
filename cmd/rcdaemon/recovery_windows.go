//go:build windows

package main

import (
	"time"

	"golang.org/x/sys/windows/svc/mgr"
)

// ensureServiceRecovery configures the Windows service to restart automatically when
// the process exits unexpectedly. This is idempotent and also upgrades services that
// were installed before restart-on-failure was added to `rcdaemon install`.
func ensureServiceRecovery(name string) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()

	s, err := m.OpenService(name)
	if err != nil {
		return err
	}
	defer s.Close()

	actions := []mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
	}
	if err := s.SetRecoveryActions(actions, 60); err != nil {
		return err
	}

	cfg, err := s.Config()
	if err == nil && cfg.StartType == mgr.StartAutomatic && !cfg.DelayedAutoStart {
		cfg.DelayedAutoStart = true
		if uErr := s.UpdateConfig(cfg); uErr != nil {
			return uErr
		}
	}
	return nil
}
