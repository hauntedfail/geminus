package chat

import (
	"context"
	"strings"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2p"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

// p2pOTAChecks is owned by the TUI event loop. Stop joins its worker before a
// privacy transition; the worker captures its callback, never the mutable UI OTA.
type p2pOTAChecks struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (c *p2pOTAChecks) Start(parent context.Context, ota p2pOTA, results chan<- string) {
	if ota == nil {
		return
	}
	if c.done != nil {
		select {
		case <-c.done:
			c.Stop()
		default:
			return
		}
	}
	ctx, cancel := context.WithCancel(parent)
	c.cancel = cancel
	c.done = make(chan struct{})
	done := c.done
	go func() {
		defer close(done)
		newer, auto := ota.CheckNewer(ctx)
		if ctx.Err() != nil || newer == "" {
			return
		}
		if auto {
			if _, installed, err := ota.RunCommand(ctx, ""); err == nil && installed {
				newer = "auto:" + newer
			}
		}
		if ctx.Err() == nil {
			select {
			case results <- newer:
			default:
			}
		}
	}()
}

func (c *p2pOTAChecks) Stop() {
	if c == nil || c.cancel == nil {
		return
	}
	c.cancel()
	<-c.done
	c.cancel, c.done = nil, nil
}

func disableP2POTA(tier p2pwire.TransportMode, ota *p2pOTA, ticker **time.Ticker, ticks *<-chan time.Time) {
	if tier != p2pwire.ModeP2PPrivacyTier2 {
		return
	}
	*ota = nil
	if *ticker != nil {
		(*ticker).Stop()
		*ticker = nil
	}
	*ticks = nil
}

// Both interactive frontends use this transition. Join pending clearnet work
// before dialing Tor; a failed switch retains Tier 1 OTA for the next tick.
func switchP2PSessionTransport(ctx context.Context, conn *p2pConnector, cfg *p2pConfig, name string,
	ota *p2pOTA, ticker **time.Ticker, ticks *<-chan time.Time, checks *p2pOTAChecks,
) (*p2p.Endpoint, error) {
	if spec, ok := cfg.transports[strings.ToLower(strings.TrimSpace(name))]; ok && spec.NormalizedDriver() == "tor" {
		checks.Stop()
	}
	ep, err := conn.SwitchTransport(ctx, *cfg, name)
	if err != nil {
		return nil, err
	}
	*cfg = conn.Config()
	disableP2POTA(conn.Tier(), ota, ticker, ticks)
	return ep, nil
}
