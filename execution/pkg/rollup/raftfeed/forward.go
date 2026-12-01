package raftfeed

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/hashicorp/raft"

	"github.com/meta-node-blockchain/meta-node/pkg/logger"
)

// Follower -> leader submit channel (SEQUENCER_SCHEMAS §1.5). A dedicated internal port, authenticated with an
// HMAC over (node id, timestamp, body hash). The timestamp only limits replay of the internal channel; it never
// reaches a batch.
const (
	submitPath         = "/raft/v1/submit"
	registerPath       = "/raft/v1/register"
	registerStatusPath = "/raft/v1/register/status"
	hdrNode            = "X-Rollup-Node"
	hdrTs              = "X-Rollup-Ts"
	hdrMac             = "X-Rollup-Mac"
	hdrLeader          = "X-Rollup-Leader"
	maxForwardSkew     = 30 * time.Second
	// the client must outlast the leader's own wait for the commit. That wait restarts after every chunk of a
	// multi-chunk batch (submitLocal), so this bound only covers a batch that fits in one chunk -- always the case
	// with the default propose_queue_size; a tiny queue plus very slow storage can outlast it and the caller resends.
	forwardTimeout  = submitCommitTimeout + 3*time.Second
	maxForwardBody  = 64 << 20 // hard cap on what the internal port will read
	maxRegisterBody = 8 << 10
)

// forwardMAC authenticates (node id, timestamp, endpoint path, body hash). Every field is length-prefixed so the
// concatenation is unambiguous, and the path is bound so a MAC captured for one endpoint cannot be replayed
// against another (e.g. a submit MAC against an admin operation).
func forwardMAC(secret []byte, nodeID string, tsMs int64, path string, body []byte) string {
	sum := sha256.Sum256(body)
	m := hmac.New(sha256.New, secret)
	for _, f := range [][]byte{[]byte(nodeID), []byte(strconv.FormatInt(tsMs, 10)), []byte(path), sum[:]} {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(f)))
		m.Write(l[:])
		m.Write(f)
	}
	return hex.EncodeToString(m.Sum(nil))
}

// submitStatus is what the leader answers for a batch (mirrors the HTTP codes of §1.5).
type submitStatus int

const (
	statusAccepted submitStatus = http.StatusOK
	statusRedirect submitStatus = http.StatusTemporaryRedirect
	statusTooLarge submitStatus = http.StatusRequestEntityTooLarge
	statusFull     submitStatus = http.StatusTooManyRequests
	statusNoLeader submitStatus = http.StatusServiceUnavailable
	// statusUncommitted: queued but not committed (leadership lost, or no quorum within submitCommitTimeout).
	statusUncommitted submitStatus = http.StatusGatewayTimeout
)

func (n *Node) readSignedForwardRequest(w http.ResponseWriter, r *http.Request, maxBody int64) ([]byte, bool) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return nil, false
	}
	if !n.verifyForwardAuth(r, body) {
		sender := r.Header.Get(hdrNode)
		logger.Error("❌ [RAFT-FWD] rejected %s from %q (bad mac / unknown node / clock skew)", r.URL.Path, sender)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, false
	}
	return body, true
}

func (n *Node) handleSubmit(w http.ResponseWriter, r *http.Request) {
	body, ok := n.readSignedForwardRequest(w, r, maxForwardBody)
	if !ok {
		return
	}
	switch st := n.submitLocal(body); st {
	case statusRedirect:
		if addr, ok := n.leaderForwardAddr(); ok {
			w.Header().Set(hdrLeader, addr)
		}
		w.WriteHeader(int(st))
	default:
		w.WriteHeader(int(st))
	}
}

type registerForwardReq struct {
	Address string `json:"address"`
	UserSig []byte `json:"user_sig,omitempty"`
}

type registerErrorResp struct {
	Error string `json:"error"`
}

func (n *Node) handleRegisterCommon(w http.ResponseWriter, r *http.Request, submit bool) {
	body, ok := n.readSignedForwardRequest(w, r, maxRegisterBody)
	if !ok {
		return
	}
	var req registerForwardReq
	if err := json.Unmarshal(body, &req); err != nil || !common.IsHexAddress(req.Address) {
		writeJSON(w, http.StatusBadRequest, registerErrorResp{Error: "invalid registration request"})
		return
	}
	if !n.canLeadWork() {
		writeJSON(w, http.StatusServiceUnavailable, registerErrorResp{Error: "leader unavailable"})
		return
	}
	if !n.IsLeader() {
		if addr, ok := n.leaderForwardAddr(); ok {
			w.Header().Set(hdrLeader, addr)
			writeJSON(w, http.StatusTemporaryRedirect, registerErrorResp{Error: "not leader"})
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, registerErrorResp{Error: "no leader"})
		return
	}
	h := n.registrationHandler()
	if h == nil {
		writeJSON(w, http.StatusServiceUnavailable, registerErrorResp{Error: "registration handler unavailable"})
		return
	}
	addr := common.HexToAddress(req.Address)
	if !submit {
		writeJSON(w, http.StatusOK, h.Status(addr))
		return
	}
	res, err := h.Submit(addr, req.UserSig)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, ErrRegistrationBusy) {
			code = http.StatusTooManyRequests
		}
		writeJSON(w, code, registerErrorResp{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (n *Node) handleRegister(w http.ResponseWriter, r *http.Request) {
	n.handleRegisterCommon(w, r, true)
}

func (n *Node) handleRegisterStatus(w http.ResponseWriter, r *http.Request) {
	n.handleRegisterCommon(w, r, false)
}

func (n *Node) signedForwardPost(addr, path, contentType string, body []byte) (int, http.Header, []byte, error) {
	ts := n.now().UnixMilli()
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set(hdrNode, n.cfg.NodeID)
	req.Header.Set(hdrTs, strconv.FormatInt(ts, 10))
	req.Header.Set(hdrMac, forwardMAC(n.secret, n.cfg.NodeID, ts, path, body))
	resp, err := n.client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, resp.Header, nil, err
	}
	return resp.StatusCode, resp.Header, respBody, nil
}

// ForwardRegisterAccount submits an account registration to the active Raft leader.
func (n *Node) ForwardRegisterAccount(addr common.Address, userSig []byte) (RegistrationStatusResult, error) {
	return n.forwardRegisterRPC(registerPath, registerForwardReq{Address: addr.Hex(), UserSig: userSig}, false)
}

// HandOffRegisterAccount sends a registration request to ANOTHER node acting as leader and never handles it locally:
// it fails if this node is (or is told it is) the leader. A nil error therefore means a remote leader accepted and
// persisted the request, which is what a follower needs before dropping its own copy.
func (n *Node) HandOffRegisterAccount(addr common.Address, userSig []byte) (RegistrationStatusResult, error) {
	return n.forwardRegisterRPC(registerPath, registerForwardReq{Address: addr.Hex(), UserSig: userSig}, true)
}

// ForwardRegistrationStatus queries the active Raft leader's registration table for addr.
func (n *Node) ForwardRegistrationStatus(addr common.Address) (RegistrationStatusResult, error) {
	return n.forwardRegisterRPC(registerStatusPath, registerForwardReq{Address: addr.Hex()}, false)
}

var errHandOffToSelf = errors.New("this node is the raft leader: nothing to hand off")

// forwardRegisterRPC sends payload to the leader. With remoteOnly it never answers locally and refuses any target
// that is this node itself (including a redirect back to it).
func (n *Node) forwardRegisterRPC(path string, payload registerForwardReq, remoteOnly bool) (RegistrationStatusResult, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return RegistrationStatusResult{}, err
	}
	selfAddr, _ := n.forwardAddrFor(raft.ServerID(n.cfg.NodeID))
	isSelf := func(target string) bool { return selfAddr != "" && target == selfAddr }
	if remoteOnly {
		if n.IsLeader() {
			return RegistrationStatusResult{}, errHandOffToSelf
		}
		if _, id := n.raft.LeaderWithID(); string(id) == n.cfg.NodeID {
			return RegistrationStatusResult{}, errHandOffToSelf
		}
	} else if n.IsLeader() && n.canLeadWork() {
		if h := n.registrationHandler(); h != nil {
			addr := common.HexToAddress(payload.Address)
			if path == registerPath {
				return h.Submit(addr, payload.UserSig)
			}
			return h.Status(addr), nil
		}
		return RegistrationStatusResult{}, errors.New("registration handler unavailable")
	}

	target, ok := n.leaderForwardAddr()
	if !ok {
		return RegistrationStatusResult{}, errors.New("no active raft leader available")
	}
	for attempt := 0; attempt < 2; attempt++ {
		if remoteOnly && isSelf(target) {
			return RegistrationStatusResult{}, errHandOffToSelf
		}
		code, hdr, respBody, err := n.signedForwardPost(target, path, "application/json", body)
		if err != nil {
			return RegistrationStatusResult{}, fmt.Errorf("forward %s to leader %s failed: %w", path, target, err)
		}
		if code == http.StatusTemporaryRedirect {
			if next := hdr.Get(hdrLeader); next != "" && next != target {
				target = next
				continue
			}
			if next, ok := n.leaderForwardAddr(); ok && next != target {
				target = next
				continue
			}
		}
		if code == http.StatusOK {
			var res RegistrationStatusResult
			if err := json.Unmarshal(respBody, &res); err != nil {
				return RegistrationStatusResult{}, fmt.Errorf("decode leader response: %w", err)
			}
			return res, nil
		}
		var errResp registerErrorResp
		if json.Unmarshal(respBody, &errResp) == nil && errResp.Error != "" {
			return RegistrationStatusResult{}, errors.New(errResp.Error)
		}
		return RegistrationStatusResult{}, fmt.Errorf("leader returned status %d", code)
	}
	return RegistrationStatusResult{}, errors.New("no active raft leader available after redirect")
}

// forwardToLeader sends the batch to the current leader. It returns the submitStatus reported by the leader.
func (n *Node) forwardToLeader(batch []byte) submitStatus {
	limit := n.MaxBatchBytes()
	if len(batch) > maxForwardBody || len(batch) > limit {
		pieces, err := splitBatch(batch, limit)
		if err != nil {
			return statusTooLarge
		}
		for _, p := range pieces {
			st := n.forwardSingleBatch(p)
			if st != statusAccepted {
				return st
			}
		}
		return statusAccepted
	}
	return n.forwardSingleBatch(batch)
}

func (n *Node) forwardSingleBatch(batch []byte) submitStatus {
	addr, ok := n.leaderForwardAddr()
	if !ok {
		return statusNoLeader
	}
	ts := n.now().UnixMilli()
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+submitPath, bytes.NewReader(batch))
	if err != nil {
		return statusNoLeader
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set(hdrNode, n.cfg.NodeID)
	req.Header.Set(hdrTs, strconv.FormatInt(ts, 10))
	req.Header.Set(hdrMac, forwardMAC(n.secret, n.cfg.NodeID, ts, submitPath, batch))
	resp, err := n.client.Do(req)
	if err != nil {
		return statusNoLeader // leader unreachable: the caller keeps the batch and retries
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	switch resp.StatusCode {
	case http.StatusOK:
		return statusAccepted
	case http.StatusRequestEntityTooLarge:
		n.dropped.Add(1)
		logger.Error("❌ [RAFT-FWD] leader refused a batch as too large; dropping it")
		return statusTooLarge
	case http.StatusTooManyRequests:
		return statusFull
	case http.StatusTemporaryRedirect:
		return statusRedirect
	case http.StatusGatewayTimeout:
		return statusUncommitted
	case http.StatusUnauthorized:
		logger.Error("❌ [RAFT-FWD] leader rejected our MAC/clock (check forward_secret_file and system time)")
		return statusNoLeader
	}
	return statusNoLeader
}

func (n *Node) leaderForwardAddr() (string, bool) {
	_, id := n.raft.LeaderWithID()
	if id == "" {
		return "", false
	}
	return n.forwardAddrFor(id)
}

func macEqual(a, b []byte) bool { return hmac.Equal(a, b) }
