package pipeline

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"time"

	"lyragate/internal/config"
)

// SessionMeta carries the conversation-scoped identifiers sent to upstream: a
// numeric decimal sessionId plus cascade and trajectory UUIDs for requestId and
// request.labels.
type SessionMeta struct {
	ID           string
	CascadeID    string
	TrajectoryID string
}

// SessionTracker assigns a stable per-conversation sessionId that rotates
// only after 30-60m idle or when a conversation reset is detected (message
// count drops or initial prefix changes completely).
type SessionTracker struct {
	clock       func() time.Time
	idleTimeout time.Duration

	mu       sync.Mutex
	sessions map[string]*sessionEntry
}

type sessionEntry struct {
	id           string
	cascadeID    string
	trajectoryID string
	msgCount     int
	prefixHash   string
	lastUsed     time.Time
}

// NewSessionTracker creates a SessionTracker with an idle timeout clamped to
// [ConversationIdleMin, ConversationIdleMax].
func NewSessionTracker(clock func() time.Time, idleTimeout time.Duration) *SessionTracker {
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	if idleTimeout < config.ConversationIdleMin || idleTimeout > config.ConversationIdleMax {
		idleTimeout = config.ConversationIdleMin
	}
	return &SessionTracker{
		clock:       clock,
		idleTimeout: idleTimeout,
		sessions:    make(map[string]*sessionEntry),
	}
}

// SessionID returns the active numeric sessionId for the conversation
// represented by openAIBody (scoped by accountID + model family or key).
func (s *SessionTracker) SessionID(scope string, openAIBody []byte) string {
	return s.SessionMeta(scope, openAIBody).ID
}

// SessionMeta returns the active conversation identifiers (numeric sessionId,
// cascade UUID, and trajectory UUID), rotating only after idle or conversation
// reset.
func (s *SessionTracker) SessionMeta(scope string, openAIBody []byte) SessionMeta {
	msgCount, prefixHash := extractConversationShape(openAIBody)
	now := s.clock()

	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.sessions[scope]
	reset := !ok ||
		now.Sub(cur.lastUsed) >= s.idleTimeout ||
		msgCount < cur.msgCount ||
		(prefixHash != "" && cur.prefixHash != "" && prefixHash != cur.prefixHash)
	if reset {
		cur = &sessionEntry{
			id:           newNumericSessionID(),
			cascadeID:    newUUID(),
			trajectoryID: newUUID(),
			msgCount:     msgCount,
			prefixHash:   prefixHash,
			lastUsed:     now,
		}
		s.sessions[scope] = cur
		return SessionMeta{ID: cur.id, CascadeID: cur.cascadeID, TrajectoryID: cur.trajectoryID}
	}
	cur.msgCount = msgCount
	if cur.prefixHash == "" {
		cur.prefixHash = prefixHash
	}
	cur.lastUsed = now
	return SessionMeta{ID: cur.id, CascadeID: cur.cascadeID, TrajectoryID: cur.trajectoryID}
}

func extractConversationShape(openAIBody []byte) (int, string) {
	var req struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if json.Unmarshal(openAIBody, &req) != nil {
		return 0, ""
	}
	if len(req.Messages) == 0 {
		return 0, ""
	}
	sum := sha256.Sum256(req.Messages[0])
	return len(req.Messages), hex.EncodeToString(sum[:])
}

func newNumericSessionID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	val := binary.BigEndian.Uint64(b[:]) & ((1 << 63) - 1)
	if val == 0 {
		val = 1
	}
	return strconv.FormatUint(val, 10)
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func deterministicSessionMeta(scope string, openAIBody []byte) SessionMeta {
	_, prefixHash := extractConversationShape(openAIBody)
	seed := scope + ":" + prefixHash
	return SessionMeta{
		ID:           deterministicNumericID("session:" + seed),
		CascadeID:    deterministicUUID("cascade:" + seed),
		TrajectoryID: deterministicUUID("trajectory:" + seed),
	}
}

func deterministicNumericID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	val := binary.BigEndian.Uint64(sum[:8]) & ((1 << 63) - 1)
	if val == 0 {
		val = 1
	}
	return strconv.FormatUint(val, 10)
}

func deterministicUUID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	var b [16]byte
	copy(b[:], sum[:16])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
