//go:build !windows

package main

// ensureServiceRecovery is a no-op outside Windows: the systemd unit installed by
// `rcdaemon install` already uses Restart=always.
func ensureServiceRecovery(string) error { return nil }
