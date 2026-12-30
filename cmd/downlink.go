package cmd

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/perfect-panel/ppanel-node/api/panel"
	"github.com/perfect-panel/ppanel-node/common/logx"
)

type downlinkDelivery struct {
	event panel.NodeDownlinkEvent
	done  chan error
}

func startDownlink(client *panel.ServerClient, pending *pendingNodeUpdate, restart chan<- *pendingNodeUpdate, events chan<- downlinkDelivery) func() {
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		runDownlink(ctx, client, pending, restart, events, nodeUpdateReconnectMax, nodeUpdatePollInterval)
	}()
	return func() {
		cancel()
		<-stopped
	}
}

func runDownlink(ctx context.Context, client *panel.ServerClient, pending *pendingNodeUpdate, restart chan<- *pendingNodeUpdate, events chan<- downlinkDelivery, reconnectMax, pollInterval time.Duration) {
	commands := make(chan panel.NodeUpdateCommand, 1)
	var commandMu sync.Mutex
	var lastNonce string
	// Reconnects and HTTP fallback can replay the same command while its receipt is pending.
	submit := func(ctx context.Context, cmd panel.NodeUpdateCommand) {
		commandMu.Lock()
		defer commandMu.Unlock()
		if cmd.Nonce == "" || cmd.Nonce == lastNonce || ctx.Err() != nil {
			return
		}
		select {
		case commands <- cmd:
			lastNonce = cmd.Nonce
		case <-ctx.Done():
		}
	}
	if pending != nil {
		submit(ctx, panel.NodeUpdateCommand{Nonce: pending.Nonce, Version: pending.Version})
	}
	var workers sync.WaitGroup
	workers.Go(func() { runNodeUpdates(ctx, client, restart, commands) })
	defer workers.Wait()

	deliver := func(event panel.NodeDownlinkEvent) error {
		delivery := downlinkDelivery{event: event, done: make(chan error, 1)}
		select {
		case events <- delivery:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case err := <-delivery.done:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	var stopPolling context.CancelFunc
	delay := min(time.Second, reconnectMax)
	for ctx.Err() == nil {
		streaming := false
		err := client.StreamNodeDownlinkEvents(ctx, func(event panel.NodeDownlinkEvent) error {
			switch event.Type {
			case "server.snapshot":
				if err := deliver(event); err != nil {
					return err
				}
				streaming = true
				delay = min(time.Second, reconnectMax)
				if stopPolling != nil {
					stopPolling()
					stopPolling = nil
					logx.Component("server").Info("sse downlink restored")
				}
			case "server.alive":
				if streaming {
					return deliver(event)
				}
			case "server.update":
				if !streaming || event.Nonce == "" || event.Version == "" {
					return fmt.Errorf("invalid downlink update event")
				}
				submit(ctx, panel.NodeUpdateCommand{Nonce: event.Nonce, Version: event.Version})
			}
			return nil
		})
		if ctx.Err() != nil {
			return
		}
		if streaming {
			_ = deliver(panel.NodeDownlinkEvent{Type: "stream.disconnected"})
		}
		if stopPolling == nil {
			logx.Component("server").WithError(err).Warn("sse downlink fell back to http polling")
			pollCtx, cancel := context.WithCancel(ctx)
			stopPolling = cancel
			workers.Go(func() { pollUpdateCommands(pollCtx, client, submit, pollInterval) })
		}
		if !waitNodeUpdateRetry(ctx, delay) {
			return
		}
		delay = min(delay*2, reconnectMax)
	}
}

func pollUpdateCommands(ctx context.Context, client *panel.ServerClient, submit func(context.Context, panel.NodeUpdateCommand), interval time.Duration) {
	for ctx.Err() == nil {
		command, err := client.GetNodeUpdateCommand(ctx)
		if err != nil {
			logx.Component("update").WithError(err).Debug("poll node update command failed")
		} else if command != nil {
			submit(ctx, *command)
		}
		if !waitNodeUpdateRetry(ctx, interval) {
			return
		}
	}
}
