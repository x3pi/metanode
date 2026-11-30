// network/server.go

package network

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/meta-node-blockchain/meta-node/pkg/bls"
	p_common "github.com/meta-node-blockchain/meta-node/pkg/common"
	"github.com/meta-node-blockchain/meta-node/pkg/logger"
	pb "github.com/meta-node-blockchain/meta-node/pkg/proto"
	"github.com/meta-node-blockchain/meta-node/types/network"
)

const (
	assumedParentConnectionType = "PARENT"
)

type SocketServer struct {
	connectionsManager     network.ConnectionsManager
	listener               net.Listener
	handler                network.Handler
	config                 *Config
	version                string
	keyPair                *bls.KeyPair
	ctx                    context.Context
	cancelFunc             context.CancelFunc
	onConnectedCallBack    []func(connection network.Connection)
	onDisconnectedCallBack []func(connection network.Connection)
	requestChan            chan network.Request
	initChan               chan network.Request // dedicated channel cho InitConnection
	closeMu                sync.RWMutex         // protects sends against channel close in Stop()
	wg                     sync.WaitGroup
	closeOnce              sync.Once      // GO-H3: ensure requestChan closed exactly once
	connSem                chan struct{}  // GO-M2: max concurrent connections semaphore
	maxConnsPerIP          int            // NET-02: max concurrent connections per remote IP
	ipMu                   sync.Mutex     // NET-02: protects ipConns
	ipConns                map[string]int // NET-02: active connections per IP
	errLogMu               sync.Mutex
	errLogState            map[string]handlerErrLogEntry
}

type handlerErrLogEntry struct {
	lastLogged time.Time
	suppressed int
}

const handlerErrLogWindow = 60 * time.Second

func (s *SocketServer) logIPRateLimitedWarn(remoteAddr, eventKey, msgFmt string, args ...interface{}) {
	host := remoteAddr
	if h, _, splitErr := net.SplitHostPort(remoteAddr); splitErr == nil {
		host = h
	}
	key := host + "|" + eventKey
	now := time.Now()

	s.errLogMu.Lock()
	if s.errLogState == nil {
		s.errLogState = make(map[string]handlerErrLogEntry)
	} else if len(s.errLogState) > 1024 {
		// Bound cardinality if many distinct IPs flood invalid commands.
		clear(s.errLogState)
	}
	entry := s.errLogState[key]
	if !entry.lastLogged.IsZero() && now.Sub(entry.lastLogged) < handlerErrLogWindow {
		entry.suppressed++
		s.errLogState[key] = entry
		s.errLogMu.Unlock()
		return
	}
	suppressed := entry.suppressed
	s.errLogState[key] = handlerErrLogEntry{lastLogged: now, suppressed: 0}
	s.errLogMu.Unlock()

	msg := fmt.Sprintf(msgFmt, args...)
	if suppressed > 0 {
		logger.Warn("%s (suppressed=%d in last %v)", msg, suppressed, handlerErrLogWindow)
		return
	}
	logger.Warn("%s", msg)
}

func (s *SocketServer) logHandlerErrorRateLimited(workerID int, remoteAddr, cmd string, err error) {
	s.logIPRateLimitedWarn(
		remoteAddr,
		cmd,
		"Worker %d: Error from handler while processing request from %s (Command: %s): %v",
		workerID, remoteAddr, cmd, err,
	)
}

func NewSocketServer(
	cfg *Config,
	keyPair *bls.KeyPair,
	connectionsManager network.ConnectionsManager,
	handler network.Handler,
	version string,
) (network.SocketServer, error) {
	if cfg == nil {
		cfg = DefaultConfig()
	} else {
		// Copy để không mutate object của caller
		cfgCopy := *cfg
		cfg = &cfgCopy
	}
	if keyPair == nil {
		return nil, errors.New("NewSocketServer: keyPair cannot be nil")
	}
	if connectionsManager == nil {
		return nil, errors.New("NewSocketServer: connectionsManager cannot be nil")
	}
	if handler == nil {
		return nil, errors.New("NewSocketServer: handler cannot be nil")
	}

	ctx, cancelFunc := context.WithCancel(context.Background())
	maxConns := cfg.MaxConnections
	if maxConns <= 0 {
		maxConns = 1000
	}
	maxConnsPerIP := cfg.MaxConnectionsPerIP
	if maxConnsPerIP <= 0 {
		maxConnsPerIP = 100
	}
	if cfg.InitWorkerPoolSize <= 0 {
		cfg.InitWorkerPoolSize = 2
	}
	if cfg.InitChanSize <= 0 {
		cfg.InitChanSize = 256
	}
	if cfg.RequestChanSize <= 0 {
		cfg.RequestChanSize = 500000
	}
	s := &SocketServer{
		config:             cfg,
		keyPair:            keyPair,
		connectionsManager: connectionsManager,
		handler:            handler,
		version:            version,
		ctx:                ctx,
		cancelFunc:         cancelFunc,
		requestChan:        make(chan network.Request, cfg.RequestChanSize),
		initChan:           make(chan network.Request, cfg.InitChanSize),
		connSem:            make(chan struct{}, maxConns),
		maxConnsPerIP:      maxConnsPerIP,
		ipConns:            make(map[string]int),
	}
	return s, nil
}

type initDoneRequest struct {
	network.Request
	resultChan chan error
}

func (r *initDoneRequest) Done(err error) {
	if r.resultChan != nil {
		select {
		case r.resultChan <- err:
		default:
		}
	}
}

func (s *SocketServer) startWorkerPool() {
	workerCount := s.config.HandlerWorkerPoolSize

	s.wg.Add(workerCount)
	activeWorkers := int32(0)
	processedRequests := int64(0)

	for i := 0; i < workerCount; i++ {
		go func(workerID int) {
			defer s.wg.Done()
			for {
				select {
				case <-s.ctx.Done():
					return
				case request, ok := <-s.requestChan:
					if !ok {
						return
					}
					if request == nil {
						continue
					}

					func() {
						atomic.AddInt32(&activeWorkers, 1)
						defer atomic.AddInt32(&activeWorkers, -1)
						atomic.AddInt64(&processedRequests, 1)

						var handlerErr error
						// Ensure request is put back into the pool after handling
						defer func() {
							if d, ok := request.(interface{ Done(error) }); ok {
								d.Done(handlerErr)
							}
							if wrapped, ok := request.(*initDoneRequest); ok {
								if req, ok := wrapped.Request.(*Request); ok {
									requestPool.Put(req)
								}
							} else if req, ok := request.(*Request); ok {
								requestPool.Put(req)
							}
						}()

						if err := s.handler.HandleRequest(request); err != nil {
							handlerErr = err
							s.logHandlerErrorRateLimited(
								workerID,
								request.Connection().RemoteAddrSafe(),
								request.Message().Command(),
								err,
							)
						}
					}()
				}
			}
		}(i)
	}

	// Log worker pool stats periodically
	go s.logStats(&activeWorkers, &processedRequests, workerCount)
}

func (s *SocketServer) startInitWorkerPool() {
	workerCount := 2
	if s.config != nil && s.config.InitWorkerPoolSize > 0 {
		workerCount = s.config.InitWorkerPoolSize
	}
	s.wg.Add(workerCount)

	for i := 0; i < workerCount; i++ {
		go func(workerID int) {
			defer s.wg.Done()
			for {
				select {
				case <-s.ctx.Done():
					return
				case request, ok := <-s.initChan:
					if !ok {
						return
					}
					if request == nil {
						continue
					}
					// Bọc trong func() để defer chạy sau MỖI request,
					// không phải khi goroutine return.
					func() {
						var handlerErr error
						defer func() {
							if d, ok := request.(interface{ Done(error) }); ok {
								d.Done(handlerErr)
							}
							// Trả *Request về pool — unwrap initDoneRequest nếu cần
							if wrapped, ok := request.(*initDoneRequest); ok {
								if req, ok := wrapped.Request.(*Request); ok {
									requestPool.Put(req)
								}
							} else if req, ok := request.(*Request); ok {
								requestPool.Put(req)
							}
						}()
						if err := s.handler.HandleRequest(request); err != nil {
							handlerErr = err
							logger.Warn(
								"InitWorker %d: Error from handler while processing InitConnection from %s: %v",
								workerID,
								request.Connection().RemoteAddrSafe(),
								err,
							)
						}
					}()
				}
			}
		}(i)
	}
}

// HandleConnection processes commands from a single connection.
// RACE CONDITION FIXES:
//  1. InitConnection uses BLOCKING send (never dropped even when requestChan is full)
//  2. initReady gate ensures all other commands WAIT until InitConnection is queued
//     This guarantees ProcessInitConnection runs before SendTransaction for the same client
func (s *SocketServer) HandleConnection(conn network.Connection) error {
	requestChan, errorChan := conn.RequestChan()
	if requestChan == nil || errorChan == nil {
		return errors.New("request or error channel is nil")
	}

	// Ensure the connection is cleaned up when this handler exits for any reason
	defer func() {
		if r := recover(); r != nil {
			if s.ctx.Err() == nil {
				panic(r)
			}
		}
		s.OnDisconnect(conn)  // This calls RemoveConnection
		_ = conn.Disconnect() // This closes the TCP conn and channels
	}()

	// ─── InitReady Gate ─────────────────────────────────────────────────────
	// All non-InitConnection commands MUST wait until InitConnection has been
	// successfully queued to the worker pool. This prevents race conditions
	// where SendTransaction is processed before ProcessInitConnection.
	initReady := make(chan struct{})
	initOnce := &sync.Once{}

	// Timeout: if no InitConnection arrives within 30s, unblock to avoid deadlock
	// (e.g. internal connections that don't send InitConnection)
	go func() {
		timer := time.NewTimer(30 * time.Second)
		defer timer.Stop()
		select {
		case <-initReady:
			// Already signaled, nothing to do
		case <-timer.C:
			initOnce.Do(func() {
				remote := conn.RemoteAddrSafe()
				s.logIPRateLimitedWarn(remote, "InitConnectionTimeout",
					"HandleConnection: InitConnection not received within 30s from %s, unblocking gate", remote)
				close(initReady)
			})
		}
	}()

	// dispatch hands one received request to the worker pool. It returns a non-nil error only when the connection
	// handler must stop (server shutting down).
	dispatch := func(request network.Request) error {
		cmd := request.Message().Command()

		if cmd == p_common.InitConnection {
			if s.ctx.Err() != nil {
				return s.ctx.Err()
			}
			resultChan := make(chan error, 1)
			wrapped := &initDoneRequest{
				Request:    request,
				resultChan: resultChan,
			}

			// ── Push vào initChan (có ctx.Done() để thoát an toàn khi shutdown) ──
			queued := false
			s.closeMu.RLock()
			if s.ctx.Err() != nil {
				s.closeMu.RUnlock()
				return s.ctx.Err()
			}
			select {
			case s.initChan <- wrapped:
				s.closeMu.RUnlock()
				queued = true
			case <-s.ctx.Done():
				s.closeMu.RUnlock()
				return s.ctx.Err() // server đang shutdown, không panic
			case <-time.After(2 * time.Second):
				s.closeMu.RUnlock()
				logger.Error("HandleConnection: InitConnection push timeout (2s) for %s", conn.RemoteAddrSafe())
				// last-resort non-blocking retry
				s.closeMu.RLock()
				if s.ctx.Err() != nil {
					s.closeMu.RUnlock()
					return s.ctx.Err()
				}
				select {
				case s.initChan <- wrapped:
					s.closeMu.RUnlock()
					queued = true
				default:
					s.closeMu.RUnlock()
					logger.Error("HandleConnection: InitConnection DROPPED for %s", conn.RemoteAddrSafe())
					if req, ok := request.(*Request); ok {
						requestPool.Put(req)
					}
					return errors.New("InitConnection dropped: initChan full")
				}
			}

			if queued {
				// ── Chờ worker xử lý xong ──
				select {
				case err := <-resultChan:
					if err != nil {
						logger.Error("HandleConnection: InitConnection failed for %s: %v. Terminating connection.", conn.RemoteAddrSafe(), err)
						return fmt.Errorf("InitConnection failed: %w", err)
					}
					initOnce.Do(func() { close(initReady) })
					return nil
				case <-s.ctx.Done():
					return s.ctx.Err()
				case <-time.After(30 * time.Second):
					logger.Error("HandleConnection: timeout (30s) waiting for InitConnection to finish for %s", conn.RemoteAddrSafe())
					return errors.New("timeout processing InitConnection")
				}
			}
			return nil
		}

		// ─── Commands requiring connection mapping (transactions, subscriptions) ────────
		// MUST wait until InitConnection has completed. This ensures ProcessInitConnection
		// runs before SendTransaction/Subscribe for the same client connection so receipts
		// and pushed events can be delivered.
		// Read-only queries (GetChainId, GetAccountState, GetNonce, GetBlockNumber, etc.)
		// do not require InitConnection and bypass this gate immediately.
		if requiresInitGate(cmd) {
			select {
			case <-initReady:
				// InitConnection already queued/completed, proceed
			case <-s.ctx.Done():
				return s.ctx.Err()
			}
		}

		// Transaction submissions are delivered losslessly: raw-tx clients are fire-and-forget, so a dropped or
		// rejected batch leaves a nonce gap for every sender in it and everything after it can never execute.
		// Wait for admission (overload gate), then block for a worker slot; only this connection's reader waits,
		// so TCP flow control slows the client down.
		if isTxSubmissionCommand(cmd) {
			alreadyAdmitted := false
			if req, ok := request.(*Request); ok && req.admitted {
				alreadyAdmitted = true
			}
			if !alreadyAdmitted {
				if gate := loadTxAdmissionGate(); gate != nil {
					if err := gate(s.ctx); err != nil {
						return err
					}
				}
			}
			s.closeMu.RLock()
			if s.ctx.Err() != nil {
				s.closeMu.RUnlock()
				return s.ctx.Err()
			}
			select {
			case <-s.ctx.Done():
				s.closeMu.RUnlock()
				return s.ctx.Err()
			case s.requestChan <- request:
				s.closeMu.RUnlock()
			}
			return nil
		}

		// Normal dispatch: non-blocking send to worker pool
		s.closeMu.RLock()
		if s.ctx.Err() != nil {
			s.closeMu.RUnlock()
			return s.ctx.Err()
		}
		select {
		case <-s.ctx.Done():
			s.closeMu.RUnlock()
			return s.ctx.Err()
		case s.requestChan <- request:
			s.closeMu.RUnlock()
			// logger.Info("⚠️  [SERVER DEBUG] Command queued to requestChan: %s", cmd)
			// Success
		default:
			s.closeMu.RUnlock()
			logger.Warn(
				"HandleConnection: Server's central request channel is full. Dropping request from %s (Command: %s)",
				conn.RemoteAddrSafe(),
				cmd,
			)
			if req, ok := request.(*Request); ok {
				requestPool.Put(req)
			}
			busyMsg := generateMessage(conn.Address(), p_common.ServerBusy, nil, s.version)
			_ = conn.SendMessage(busyMsg)
		}
		return nil
	}

	for {
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()

		case request, ok := <-requestChan:
			if !ok {
				return errors.New("connection request channel closed")
			}
			if request == nil {
				continue
			}
			if err := dispatch(request); err != nil {
				return err
			}

		case err, ok := <-errorChan:
			if !ok {
				return errors.New("connection error channel closed")
			}
			if !(errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed)) {
				logger.Error("HandleConnection: Unrecoverable error on connection %s: %v. Closing connection after delivering what is already queued.", conn.RemoteAddrSafe(), err)
			}
			// The reader stopped (the peer closed the connection, or the idle read deadline fired, or the stream broke).
			// Everything it already decoded is in requestChan, because readLoop reports its terminal error only after
			// queuing it. Deliver those requests before tearing the connection down, whatever the error was: returning
			// right away silently discards every batch still queued. That queue can be large (the server may still be
			// working through a backlog long after the client's last byte, so an idle timeout counted from the client's
			// last byte fires while up to ConnRequestChanSize batches are still waiting here).
			for {
				select {
				case request, ok := <-requestChan:
					if !ok || request == nil {
						return err
					}
					if derr := dispatch(request); derr != nil {
						return err
					}
				default:
					return err
				}
			}
		}
	}
}

func (s *SocketServer) Listen(listenAddress string) error {
	s.startWorkerPool()
	s.startInitWorkerPool()

	var err error
	s.listener, err = net.Listen("tcp", listenAddress)
	if err != nil {
		return fmt.Errorf("error listening on %s: %w", listenAddress, err)
	}
	defer s.listener.Close()
	logger.Info("Server listening on %s", listenAddress)

	for {
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		default:
			if tcpListener, ok := s.listener.(*net.TCPListener); ok {
				_ = tcpListener.SetDeadline(time.Now().Add(1 * time.Second))
			}

			tcpConn, err := s.listener.Accept()
			if err != nil {
				if opError, ok := err.(net.Error); ok && opError.Timeout() {
					continue
				}
				if s.ctx.Err() != nil {
					return s.ctx.Err()
				}
				logger.Warn("Listen: Error accepting connection: %v", err)
				continue
			}

			// Extract remote IP (strip port)
			remoteAddr := tcpConn.RemoteAddr().String()
			host, _, errSplit := net.SplitHostPort(remoteAddr)
			if errSplit != nil {
				host = remoteAddr
			}

			// NET-02: check per-IP connection limit before processing
			s.ipMu.Lock()
			currentIPCount := s.ipConns[host]
			if currentIPCount >= s.maxConnsPerIP {
				s.ipMu.Unlock()
				logger.Warn("Listen: Max per-IP connections reached (%d) for %s, rejecting", s.maxConnsPerIP, host)
				_ = tcpConn.Close()
				continue
			}
			s.ipConns[host] = currentIPCount + 1
			s.ipMu.Unlock()

			conn, errCreation := ConnectionFromTcpConnection(tcpConn, s.config)
			if errCreation != nil {
				logger.Error("Listen: Error creating Connection from TCP conn: %v", errCreation)
				s.ipMu.Lock()
				s.ipConns[host]--
				if s.ipConns[host] <= 0 {
					delete(s.ipConns, host)
				}
				s.ipMu.Unlock()
				_ = tcpConn.Close()
				continue
			}
			// GO-M2: acquire connection slot (non-blocking) — refuse if at max capacity
			select {
			case s.connSem <- struct{}{}:
				// Slot acquired — handle connection in goroutine
				go func(ip string) {
					defer func() {
						<-s.connSem
						s.ipMu.Lock()
						s.ipConns[ip]--
						if s.ipConns[ip] <= 0 {
							delete(s.ipConns, ip)
						}
						s.ipMu.Unlock()
					}() // release slot on disconnect
					s.OnConnect(conn)
					_ = s.HandleConnection(conn)
				}(host)
			default:
				logger.Warn("Listen: Max connections reached (%d), rejecting %s",
					cap(s.connSem), tcpConn.RemoteAddr())
				s.ipMu.Lock()
				s.ipConns[host]--
				if s.ipConns[host] <= 0 {
					delete(s.ipConns, host)
				}
				s.ipMu.Unlock()
				_ = tcpConn.Close()
				_ = conn.Disconnect() // Crucial to prevent goroutine leak!
			}
		}
	}
}

func (s *SocketServer) Stop() {
	logger.Info("Stopping server...")
	s.cancelFunc()
	if listener := s.listener; listener != nil {
		_ = listener.Close()
	}
	// GO-H3: use sync.Once to guarantee requestChan is closed exactly once,
	// even if Stop() is called concurrently. Workers drain via ctx.Done(),
	// so closing the channel after cancellation is safe.
	s.closeOnce.Do(func() {
		s.closeMu.Lock()
		defer s.closeMu.Unlock()
		if s.requestChan != nil {
			close(s.requestChan)
		}
		if s.initChan != nil {
			close(s.initChan)
		}
	})
	// Wait for worker pool to finish processing remaining requests
	s.wg.Wait()
	logger.Info("All workers have shut down.")
	if h, ok := s.handler.(interface{ Shutdown() }); ok {
		h.Shutdown()
	}
	logger.Info("Server stopped.")
}

func (s *SocketServer) OnConnect(conn network.Connection) {
	var addressForInitMsgBytes []byte
	parentConn := s.connectionsManager.ParentConnection()
	if parentConn != nil {
		addressForInitMsgBytes = parentConn.Address().Bytes()
	} else {
		addressForInitMsgBytes = s.keyPair.Address().Bytes()
	}
	// }
	initMsg := &pb.InitConnection{
		Address: addressForInitMsgBytes,
		Type:    "unified",
		Replace: true,
	}
	err := SendSignedMessage(conn, p_common.InitConnection, initMsg, s.version, s.keyPair)
	if err != nil {
		logger.Warn("OnConnect: Error sending INIT message to %s: %v", conn.RemoteAddrSafe(), err)
	}
	for _, callBack := range s.onConnectedCallBack {
		callBack(conn)
	}
}

func (s *SocketServer) OnDisconnect(conn network.Connection) {
	if conn == nil {
		return
	}
	s.connectionsManager.RemoveConnection(conn)
	for _, callBack := range s.onDisconnectedCallBack {
		callBack(conn)
	}
}

func (s *SocketServer) AddOnConnectedCallBack(callBack func(network.Connection)) {
	s.onConnectedCallBack = append(s.onConnectedCallBack, callBack)
}

func (s *SocketServer) AddOnDisconnectedCallBack(callBack func(network.Connection)) {
	s.onDisconnectedCallBack = append(s.onDisconnectedCallBack, callBack)
}

func (s *SocketServer) SetContext(ctx context.Context, cancelFunc context.CancelFunc) {
	if ctx == nil || cancelFunc == nil {
		return
	}
	if s.cancelFunc != nil {
		s.cancelFunc()
	}
	s.cancelFunc = cancelFunc
	s.ctx = ctx
}

// func (s *SocketServer) RetryConnectToParent(disconnectedParentConn network.Connection) {
// 	clonedParentConn := disconnectedParentConn.Clone()

// 	// Copy realConnAddr from disconnected connection
// 	if disconnectedParentConn.TcpRemoteAddr() != nil {
// 		clonedParentConn.SetRealConnAddr(disconnectedParentConn.TcpRemoteAddr().String())
// 	}

// 	go func(connToRetry network.Connection) {
// 		retryCount := 0
// 		for {
// 			select {
// 			case <-s.ctx.Done():
// 				return
// 			default:
// 			}

//				retryCount++
//				err := connToRetry.Connect()
//				if err == nil {
//					logger.Info("[SocketServer] Successfully reconnected to parent after %d attempts", retryCount)
//					s.connectionsManager.AddParentConnection(connToRetry)
//					s.OnConnect(connToRetry)
//					go s.HandleConnection(connToRetry)
//					return
//				}
//				logger.Warn("[SocketServer] Failed to reconnect to parent (attempt #%d), will retry in %s. Error: %v",
//					retryCount, s.config.RetryParentInterval, err)
//				select {
//				case <-time.After(s.config.RetryParentInterval):
//				case <-s.ctx.Done():
//					return
//				}
//			}
//		}(clonedParentConn)
//	}
func (s *SocketServer) SetKeyPair(newKeyPair *bls.KeyPair) {
	if newKeyPair == nil {
		return
	}
	s.keyPair = newKeyPair
}

func (s *SocketServer) Context() context.Context {
	return s.ctx
}

func (s *SocketServer) DebugStatus() {}
