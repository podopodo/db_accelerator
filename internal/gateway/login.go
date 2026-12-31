package gateway

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"

	protocol "github.com/podopodo/db_accelerator/internal/protocol/mysql"
	"github.com/podopodo/db_accelerator/internal/sqlscan"
)

// offeredCapabilities must match the packet format internal/wire negotiates
// with the database, because responses are passed on unchanged.
const offeredCapabilities = protocol.ClientLongPassword |
	protocol.ClientFoundRows |
	protocol.ClientLongFlag |
	protocol.ClientConnectWithDB |
	protocol.ClientIgnoreSpace |
	protocol.ClientProtocol41 |
	protocol.ClientTransactions |
	protocol.ClientSecureConnection |
	protocol.ClientMultiResults |
	protocol.ClientPSMultiResults |
	protocol.ClientPluginAuth |
	protocol.ClientConnectAttrs |
	protocol.ClientPluginAuthLenencClientData

var errAccessDenied = errors.New("client user or password did not match the accelerator login")

// tags: gateway_login, auth
func (s *Service) handleClient(ctx context.Context, client *protocol.Client) error {
	facts, err := s.serverFacts(ctx)
	if err != nil {
		s.recordRejection("database_unavailable")
		code, _, message := clientError(err)
		_, _ = client.WriteMessage(0, protocol.InitialErrorPayload(code, message))
		return err
	}
	handshake, response, sequence, err := s.login(ctx, client, facts)
	if err != nil {
		return err
	}
	session, err := s.newSession(ctx, client, facts, handshake, response)
	if err == nil {
		defer session.abandon()
		err = session.checkLogin(ctx)
	}
	if err != nil {
		code, state, message := clientError(err)
		_ = writeError(client, sequence, code, state, message)
		return err
	}
	if _, err := client.WriteMessage(sequence, protocol.OKPayload(0, 0, session.status, 0)); err != nil {
		return err
	}
	client.Authenticated(s.timeouts.idle)
	defer s.sessions.add(session.monitor)()
	return session.serve(ctx)
}

// login runs the handshake and returns the sequence id for the final reply.
// tags: gateway_login, auth, tls
func (s *Service) login(ctx context.Context, client *protocol.Client, facts *serverFacts) (*protocol.Handshake, protocol.HandshakeResponse, uint8, error) {
	var none protocol.HandshakeResponse
	config := protocol.DefaultHandshakeConfig(uint32(client.Info().ID))
	config.ServerVersion = facts.version
	config.CharsetID = facts.defaultID
	config.AuthPlugin = protocol.NativePasswordPlugin
	config.Capabilities = offeredCapabilities
	if s.clientTLS != nil {
		config.Capabilities |= protocol.ClientSSL
	}
	handshake, err := protocol.NewHandshake(config)
	if err != nil {
		return nil, none, 0, err
	}
	if err := handshake.SendGreeting(client); err != nil {
		return nil, none, 0, err
	}
	response, err := handshake.ReadResponse(client)
	if err != nil {
		_ = writeError(client, 2, 1043, "08S01", "Bad handshake: "+handshakeProblem(err))
		return nil, none, 0, err
	}
	sequence := uint8(2)
	if response.WantsTLS {
		if err := client.UpgradeTLS(ctx, s.clientTLS); err != nil {
			return nil, none, 0, fmt.Errorf("upgrade client TLS: %w", err)
		}
		if response, err = handshake.ReadResponseSequence(client, 2); err != nil {
			return nil, none, 0, err
		}
		sequence = 3
	} else if s.clientTLS != nil {
		_ = writeError(client, sequence, 3159, "HY000", "Connections using insecure transport are prohibited: Database Accelerator requires TLS")
		return nil, none, 0, errors.New("client TLS is required")
	}
	remote := client.Info().RemoteAddr
	if !s.auth.allowed(remote) {
		s.recordRejection("login_locked")
		s.telemetry.Event("error", "login_locked", "Logins from "+authKey(remote)+" are blocked for a minute after too many wrong passwords")
		_ = writeError(client, sequence, 1045, "28000", "Access denied: too many failed logins from this address")
		return nil, none, 0, errors.New("client authentication temporarily locked")
	}
	sequence, err = s.authenticate(client, handshake, response, sequence)
	if errors.Is(err, errAccessDenied) {
		s.accessDenied(remote)
		_ = writeError(client, sequence, 1045, "28000", "Access denied by Database Accelerator")
	}
	if err != nil {
		return nil, none, 0, err
	}
	s.auth.success(remote)
	return handshake, response, sequence, nil
}

// tags: gateway_login, auth, operations_log
func (s *Service) accessDenied(remote string) {
	s.auth.failure(remote)
	s.recordRejection("access_denied")
	s.telemetry.Event("warning", "access_denied", "Wrong user or password from "+authKey(remote))
}

// tags: gateway_login
func handshakeProblem(err error) string {
	if errors.Is(err, protocol.ErrUnsupportedCapability) {
		return err.Error()
	}
	return "invalid handshake response"
}

// authenticate checks the password with the plugin the client prefers. MySQL 9
// client libraries no longer include mysql_native_password; older ones do not
// know caching_sha2_password.
// tags: gateway_login, auth
func (s *Service) authenticate(client *protocol.Client, handshake *protocol.Handshake, response protocol.HandshakeResponse, sequence uint8) (uint8, error) {
	plugin, token := response.AuthPlugin, response.AuthResponse
	if plugin != protocol.CachingSHA2PasswordPlugin && plugin != protocol.NativePasswordPlugin {
		plugin, token = protocol.NativePasswordPlugin, nil
	}
	if len(token) == 0 {
		var err error
		if token, sequence, err = handshake.SwitchAuth(client, sequence, plugin); err != nil {
			return sequence, err
		}
	}
	matches := false
	if plugin == protocol.CachingSHA2PasswordPlugin {
		matches = protocol.CachingSHA2VerifierMatches(token, s.clientVerifier.cachingSHA2, handshake.Seed())
	} else {
		matches = protocol.NativePasswordVerifierMatches(token, s.clientVerifier.native, handshake.Seed())
	}
	knownUser := subtle.ConstantTimeCompare([]byte(response.Username), []byte(s.cfg.Server.MySQLClientUser)) == 1
	if !matches || !knownUser {
		return sequence, errAccessDenied
	}
	if plugin == protocol.CachingSHA2PasswordPlugin {
		return client.WriteMessage(sequence, protocol.CachingSHA2FastAuthPayload())
	}
	return sequence, nil
}

// tags: gateway_login, session_settings
func (s *Service) newSession(ctx context.Context, client *protocol.Client, facts *serverFacts, handshake *protocol.Handshake, response protocol.HandshakeResponse) (*session, error) {
	created := &session{
		service:      s,
		client:       client,
		facts:        facts,
		handshake:    handshake,
		capabilities: response.ClientCapabilities,
		statements:   make(map[uint32]*clientStatement),
		monitor:      newSessionMonitor(client, response),
	}
	created.alive = func() error {
		created.gone = client.Alive()
		return created.gone
	}
	if err := created.logIn(ctx, response); err != nil {
		return nil, err
	}
	return created, nil
}

// logIn derives the settings a direct connection would have after this login.
// tags: gateway_login, session_settings
func (s *session) logIn(ctx context.Context, response protocol.HandshakeResponse) error {
	charset, err := s.service.loginCollation(ctx, s.facts, response.CharsetID)
	if err != nil {
		return err
	}
	if unsafeClientCharset(charset.charset) {
		return unsupportedCharset(charset.charset)
	}
	settings := []sqlscan.Setting{namesSetting(charset)}
	database := response.Database
	if database == "" {
		database = s.service.cfg.Upstream.Database
	}
	if database != "" {
		settings = append(settings, databaseSetting(database))
	}
	sqlMode := s.facts.sqlMode
	if s.capabilities&protocol.ClientIgnoreSpace != 0 {
		sqlMode = joinModes(sqlMode, "IGNORE_SPACE")
		settings = append(settings, sqlscan.Setting{Key: "sql_mode", SQL: "SESSION sql_mode='" + sqlMode + "'"})
	}
	s.foundRows = s.capabilities&protocol.ClientFoundRows != 0
	s.login, s.loginMode = newProfile(settings), sqlMode
	s.restoreLogin()
	return nil
}

// changeUser serves COM_CHANGE_USER. PHP sends it whenever it reuses a
// persistent mysqli connection.
// tags: gateway_login, auth, session_settings
func (s *session) changeUser(ctx context.Context, payload []byte) error {
	remote := s.client.Info().RemoteAddr
	response, err := s.handshake.ParseChangeUser(payload, s.capabilities)
	if err != nil {
		_ = writeError(s.client, 1, 1047, "08S01", "Unknown command: malformed COM_CHANGE_USER")
		return err
	}
	sequence := uint8(1)
	if s.service.auth.allowed(remote) {
		sequence, err = s.service.authenticate(s.client, s.handshake, response, sequence)
	} else {
		err = errAccessDenied
	}
	if errors.Is(err, errAccessDenied) {
		s.service.accessDenied(remote)
		_ = writeError(s.client, sequence, 1045, "28000", "Access denied by Database Accelerator")
	}
	if err != nil {
		return err
	}
	s.abandon()
	if err = s.logIn(ctx, response); err == nil {
		err = s.checkLogin(ctx)
	}
	if err != nil {
		code, state, message := clientError(err)
		_ = writeError(s.client, sequence, code, state, message)
		return err
	}
	_, err = s.client.WriteMessage(sequence, protocol.OKPayload(0, 0, s.status, 0))
	return err
}

// tags: session_settings
func joinModes(modes, extra string) string {
	if modes == "" {
		return extra
	}
	return modes + "," + extra
}
