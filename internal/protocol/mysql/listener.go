package mysql

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/podopodo/db_accelerator/internal/pollconn"
)

type ListenerConfig struct {
	MaxConnections  int
	MaxMessageBytes int
	// IdleTimeout applies until the handler calls Client.Authenticated.
	IdleTimeout time.Duration
	// WriteTimeout bounds one blocked write to a client that stopped reading.
	// Zero uses the idle timeout.
	WriteTimeout time.Duration
}

// tags: client_protocol, admission
func (c ListenerConfig) validate() error {
	if c.MaxConnections <= 0 || c.MaxMessageBytes <= 0 || c.IdleTimeout <= 0 {
		return errors.New("mysql listener limits must be positive")
	}
	return nil
}

type ConnectionInfo struct {
	ID          uint64
	RemoteAddr  string
	ConnectedAt time.Time

	transport net.Conn // raw socket; survives a TLS upgrade
}

type Handler interface {
	Handle(context.Context, *Client) error
}

type HandlerFunc func(context.Context, *Client) error

// tags: client_protocol, admission
func (f HandlerFunc) Handle(ctx context.Context, client *Client) error {
	return f(ctx, client)
}

type ErrorHandler func(ConnectionInfo, error)

type Server struct {
	config   ListenerConfig
	handler  Handler
	onError  ErrorHandler
	nextID   atomic.Uint64
	active   atomic.Int64
	rejected atomic.Uint64

	mu          sync.Mutex
	connections map[*Client]struct{}
	draining    bool
	drain       chan struct{}
	finished    chan struct{}
}

// tags: client_protocol, admission
func NewServer(config ListenerConfig, handler Handler, onError ErrorHandler) (*Server, error) {
	if err := config.validate(); err != nil {
		return nil, err
	}
	if handler == nil {
		return nil, errors.New("mysql listener handler is required")
	}
	return &Server{
		config:      config,
		handler:     handler,
		onError:     onError,
		connections: make(map[*Client]struct{}),
		drain:       make(chan struct{}),
		finished:    make(chan struct{}),
	}, nil
}

// tags: client_protocol, admission
func (s *Server) ActiveConnections() int64 { return s.active.Load() }

// tags: client_protocol, admission
func (s *Server) RejectedConnections() uint64 { return s.rejected.Load() }

// tags: client_protocol, admission
func (s *Server) AcceptedConnections() uint64 { return s.nextID.Load() }

// Serve accepts connections from an already-bound listener. The caller owns
// address selection; Serve owns listener closure after context cancellation.
// tags: client_protocol, admission
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	if listener == nil {
		return errors.New("mysql listener is required")
	}
	serveContext, cancel := context.WithCancel(ctx)
	defer cancel()

	tokens := make(chan struct{}, s.config.MaxConnections)
	var wait sync.WaitGroup
	closed := make(chan struct{})
	go func() {
		select {
		case <-serveContext.Done():
			_ = listener.Close()
			s.closeActive()
		case <-s.drain:
			_ = listener.Close()
		case <-closed:
		}
	}()
	defer close(s.finished)
	defer close(closed)
	defer func() {
		_ = listener.Close()
		if s.isDraining() {
			// Sessions finish their open work; cancelling ctx cuts them off.
			stop := context.AfterFunc(serveContext, s.closeActive)
			wait.Wait()
			stop()
			return
		}
		cancel()
		s.closeActive()
		wait.Wait()
	}()

	backoff := time.Duration(0)
	for {
		connection, err := listener.Accept()
		if err != nil {
			if serveContext.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			if temporary, ok := err.(interface{ Temporary() bool }); ok && temporary.Temporary() {
				if backoff == 0 {
					backoff = 5 * time.Millisecond
				} else {
					backoff *= 2
				}
				if backoff > time.Second {
					backoff = time.Second
				}
				select {
				case <-time.After(backoff):
					continue
				case <-serveContext.Done():
					return nil
				}
			}
			return err
		}
		backoff = 0

		select {
		case tokens <- struct{}{}:
		case <-serveContext.Done():
			_ = connection.Close()
			return nil
		default:
			s.rejected.Add(1)
			go refuseConnection(connection)
			continue
		}

		info := ConnectionInfo{
			ID:          s.nextID.Add(1),
			RemoteAddr:  connection.RemoteAddr().String(),
			ConnectedAt: time.Now().UTC(),
			transport:   connection,
		}
		sessionCodec, _ := NewCodec(s.config.MaxMessageBytes)
		loginCodec, _ := NewCodec(min(s.config.MaxMessageBytes, loginMessageBytes))
		client := &Client{
			connection:   pollconn.WrapClient(connection),
			codec:        loginCodec,
			sessionCodec: sessionCodec,
			idleTimeout:  s.config.IdleTimeout,
			writeTimeout: s.config.WriteTimeout,
			info:         info,
		}
		s.addConnection(client)
		s.active.Add(1)
		wait.Add(1)
		go func() {
			defer wait.Done()
			defer func() { <-tokens }()
			defer s.active.Add(-1)
			defer s.removeConnection(client)
			defer connection.Close()
			defer pollconn.Session()()
			if err := s.handler.Handle(serveContext, client); err != nil && s.onError != nil {
				s.onError(info, err)
			}
		}()
	}
}

// refuseConnection tells a client why it was turned away, as MySQL does.
// tags: client_protocol, admission
func refuseConnection(connection net.Conn) {
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(time.Second))
	_ = writeFrame(connection, 0, InitialErrorPayload(1040, "Too many connections"))
}

// Drain stops accepting clients and asks sessions to end once they have no open
// transaction or running statement. It returns when all sessions are gone or
// ctx ends; the caller then cancels the Serve context to cut off the rest.
// tags: client_protocol, server_shutdown
func (s *Server) Drain(ctx context.Context) error {
	s.mu.Lock()
	if !s.draining {
		s.draining = true
		close(s.drain)
	}
	for client := range s.connections {
		client.interrupt()
	}
	s.mu.Unlock()
	select {
	case <-s.finished:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// tags: client_protocol, server_shutdown
func (s *Server) isDraining() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.draining
}

// tags: client_protocol
func (s *Server) addConnection(client *Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.connections[client] = struct{}{}
	if s.draining {
		client.interrupt()
	}
}

// tags: client_protocol
func (s *Server) removeConnection(client *Client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.connections, client)
}

// tags: client_protocol, server_shutdown
func (s *Server) closeActive() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for client := range s.connections {
		_ = client.info.transport.Close()
	}
}
