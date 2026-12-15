package cli

import (
	"errors"
	"fmt"
	"os"

	"github.com/coreos/go-systemd/v22/daemon"
)

var errSystemdSocket = errors.New("--systemd requires NOTIFY_SOCKET; start this command from a systemd Type=notify service")

func requireSystemdSocket() error {
	if os.Getenv("NOTIFY_SOCKET") == "" {
		return errSystemdSocket
	}
	return nil
}

func notifySystemdReady() error {
	sent, err := daemon.SdNotify(true, daemon.SdNotifyReady)
	if err != nil {
		return fmt.Errorf("notify systemd that startup is complete: %w", err)
	}
	if !sent {
		return errSystemdSocket
	}
	return nil
}
