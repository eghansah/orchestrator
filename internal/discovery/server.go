package discovery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eghansah/orchestrator/internal/proxycfg"
	"github.com/miekg/dns"
)

// Server keeps UDP and TCP listeners alive independently of configuration
// updates. A failed bind or listener is retried until Close is called.
type Server struct {
	handler atomic.Pointer[dns.Handler]
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	mu      sync.Mutex
	up      map[string]bool  // network → listener currently serving
	lastErr map[string]error // network → last bind/serve error
}

// Err reports nil while both the UDP and TCP listeners are serving, and
// otherwise why one is not.
func (s *Server) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, network := range []string{"udp", "tcp"} {
		if s.up[network] {
			continue
		}
		if err := s.lastErr[network]; err != nil {
			errs = append(errs, fmt.Errorf("%s listener: %w", network, err))
		} else {
			errs = append(errs, fmt.Errorf("%s listener not started yet", network))
		}
	}
	return errors.Join(errs...)
}

func (s *Server) setListener(network string, up bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.up[network] = up
	if err != nil {
		s.lastErr[network] = err
	}
}

func Start(addr string, cfg proxycfg.Config) *Server {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{cancel: cancel, up: map[string]bool{}, lastErr: map[string]error{}}
	s.Update(cfg)
	for _, network := range []string{"udp", "tcp"} {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serve(ctx, addr, network)
		}()
	}
	return s
}

func (s *Server) Update(cfg proxycfg.Config) {
	h := Handler(cfg)
	s.handler.Store(&h)
}

func (s *Server) ServeDNS(w dns.ResponseWriter, r *dns.Msg) {
	(*s.handler.Load()).ServeDNS(w, r)
}

func (s *Server) Close() {
	s.cancel()
	s.wg.Wait()
}

func (s *Server) serve(ctx context.Context, addr, network string) {
	for ctx.Err() == nil {
		ready := make(chan struct{})
		done := make(chan error, 1)
		srv := &dns.Server{Addr: addr, Net: network, Handler: s,
			NotifyStartedFunc: func() {
				slog.Info("DNS listener started", "addr", addr, "network", network)
				s.setListener(network, true, nil)
				close(ready)
			}}
		go func() { done <- srv.ListenAndServe() }()
		select {
		case <-ctx.Done():
			// Shutdown before ListenAndServe initializes the server is a no-op.
			// Wait for either successful startup or a bind error first.
			select {
			case <-ready:
				stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = srv.ShutdownContext(stopCtx)
				cancel()
				<-done
			case <-done:
			}
			return
		case err := <-done:
			if err == nil {
				err = errors.New("listener stopped")
			}
			s.setListener(network, false, err)
			slog.Error("DNS listener stopped; retrying", "addr", addr, "network", network, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}
