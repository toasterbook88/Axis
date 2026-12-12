//go:build linux

package manageddeploy

import (
	"context"
	"fmt"
	"os/signal"
	"syscall"
	"time"
)

// RunManagedServe is the Linux managed-serve command. euid is the process
// effective uid, supplied by the command so a test can refuse uid 0 without
// running as root. check loads and composes through step 7 and opens no
// socket. The serve path composes the real listeners only after that load.
func RunManagedServe(ctx context.Context, euid int, configPath string, check bool) error {
	if euid != 0 {
		return fmt.Errorf("managed target service requires effective uid 0, got %d", euid)
	}
	total, _, err := hostRAM(ctx, "linux")
	if err != nil {
		return err
	}
	cfg, err := LoadManagedTarget(configPath, 0, nil, total)
	if err != nil {
		return err
	}
	deps := managedComposeDeps{StateOwner: 0}
	if !check {
		deps.NewBroker = NewLinuxActivationBroker
		deps.NewServer = NewLinuxApplyServer
	}
	// Register signals before Compose opens the listeners, so a SIGTERM in
	// that window takes the drain path instead of the default exit.
	signalCtx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	composed, err := ComposeManagedTarget(ctx, cfg, deps, check)
	if err != nil || check {
		return err
	}
	return serveManagedTarget(signalCtx, managedServeListeners{
		Apply:       composed.Server.ServeNext,
		Broker:      composed.Broker.ServeNext,
		CloseApply:  composed.Server.Close,
		CloseBroker: composed.Broker.Close,
		Pending: func(now time.Time) bool {
			if composed.Broker == nil || composed.Broker.observer == nil {
				return false
			}
			return composed.Broker.observer.history.activationPending(now)
		},
	})
}
