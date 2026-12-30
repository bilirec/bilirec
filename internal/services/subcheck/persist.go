package subcheck

import (
	"encoding/json"
	"strconv"

	"github.com/bilirec/bilirec/internal/services/subscribe"
)

const (
	sessionKeysBucketName = "SubCheck_LiveStates"

	// persistQueueSize bounds the pending bucket writes. Overflow is dropped;
	// memory state stays authoritative and the next change rewrites it.
	persistQueueSize = 64
)

// liveStateRecord is the persisted value of SubCheck_LiveStates for one room.
type liveStateRecord struct {
	SessionKey string `json:"sessionKey"`
	// StoppedByCode marks a live session whose recording was ended by
	// application logic (manual stop, duration limit, recovery give-up,
	// exhausted retries). Such a session must not be auto-resumed.
	StoppedByCode bool `json:"stoppedByCode,omitempty"`
}

// --- private ---

// loadSessionState restores session keys and lastStopReason from the bucket,
// rewriting legacy values to JSON so the compatibility branches in
// parseLiveStateRecord can eventually be deleted.
func (s *Service) loadSessionState() {
	legacyKeys := make(map[int]liveStateRecord)
	if err := s.bucket.ForEach(func(k, v []byte) error {
		roomID, err := strconv.Atoi(string(k))
		if err != nil {
			return nil // skip invalid keys
		}
		rec, ok := parseLiveStateRecord(v)
		if !ok {
			return nil
		}
		s.sessionKeys.Store(roomID, rec)
		if v[0] != '{' {
			legacyKeys[roomID] = rec
		}
		return nil
	}); err != nil {
		log.Warnf("读取会话状态失败：%v", err)
		return
	}

	// Rewrite after ForEach so a write transaction is not nested in the open
	// read transaction.
	for roomID, rec := range legacyKeys {
		payload, err := encodeLiveStateRecord(rec)
		if err != nil {
			log.Warnf("编码房间 %d 会话状态失败：%v", roomID, err)
			continue
		}
		if err := s.bucket.Put([]byte(strconv.Itoa(roomID)), payload); err != nil {
			log.Warnf("重写房间 %d 会话状态失败：%v", roomID, err)
		}
	}
}

// queuePersist schedules a bucket write for one room without blocking the
// caller. Memory state is authoritative; a dropped item is rewritten by the
// next change or by the startup reload.
func (s *Service) queuePersist(roomID int) {
	select {
	case s.persistCh <- roomID:
	default:
		log.Warnf("会话状态落盘队列已满，房间 %d 稍后补写", roomID)
	}
}

func (s *Service) persistLoop() {
	defer s.wg.Done()
	for {
		select {
		case roomID := <-s.persistCh:
			s.persistSessionState(roomID)
		case <-s.ctx.Done():
			s.drainPersist()
			return
		}
	}
}

func (s *Service) drainPersist() {
	for {
		select {
		case roomID := <-s.persistCh:
			s.persistSessionState(roomID)
		default:
			return
		}
	}
}

// persistSessionState mirrors the current in-memory state for one room, or
// deletes the key when the session is gone.
func (s *Service) persistSessionState(roomID int) {
	key := []byte(strconv.Itoa(roomID))
	rec, ok := s.sessionKeys.Load(roomID)
	if !ok {
		if err := s.bucket.Delete(key); err != nil {
			log.Warnf("清理房间 %d 会话状态失败：%v", roomID, err)
		}
		return
	}
	payload, err := encodeLiveStateRecord(rec)
	if err != nil {
		log.Warnf("编码房间 %d 会话状态失败：%v", roomID, err)
		return
	}
	if err := s.bucket.Put(key, payload); err != nil {
		log.Warnf("保存房间 %d 会话状态失败：%v", roomID, err)
	}
}

func (s *Service) markSessionState(roomID int, sessionKey string) {
	s.sessionKeys.Store(roomID, liveStateRecord{SessionKey: sessionKey})
	s.queuePersist(roomID)
}

// markStoppedByCode marks the session as ended by application code, so a
// restart must not resume it. Memory only; the bucket write is queued.
func (s *Service) markStoppedByCode(roomID int) {
	rec, ok := s.sessionKeys.Load(roomID)
	if !ok || rec.StoppedByCode {
		return
	}
	rec.StoppedByCode = true
	s.sessionKeys.Store(roomID, rec)
	s.queuePersist(roomID)
}

func (s *Service) clearSessionState(roomID int) bool {
	s.autoStartRetry.Delete(roomID)
	_, loaded := s.sessionKeys.LoadAndDelete(roomID)
	if !loaded {
		return false
	}
	s.queuePersist(roomID)
	return true
}

func (s *Service) invalidateStaleRooms(rooms map[int]*subscribe.RoomConfig) {
	staleRooms := make([]int, 0)
	s.sessionKeys.Range(func(key int, value liveStateRecord) bool {
		if _, ok := rooms[key]; !ok {
			staleRooms = append(staleRooms, key)
		}
		return true
	})
	for _, roomID := range staleRooms {
		s.clearSessionState(roomID)
		s.m.UnregisterLiveRoom(roomID)
		log.Debugf("removed stale session state for room: %v", roomID)
	}
}

// parseLiveStateRecord decodes a bucket value. The second result is false when
// the value carries no usable session state.
func parseLiveStateRecord(v []byte) (liveStateRecord, bool) {
	if len(v) == 0 {
		return liveStateRecord{}, false
	}
	// TODO(deprecation): drop legacy [0]/[1] and plain session-key values after
	// one release that rewrites SubCheck_LiveStates to JSON on load.
	if len(v) == 1 && (v[0] == 0 || v[0] == 1) {
		return liveStateRecord{}, false
	}
	if v[0] == '{' {
		var decoded struct {
			SessionKey     string `json:"sessionKey"`
			StoppedByCode  bool   `json:"stoppedByCode"`
			// TODO(deprecation): lastStopReason was a string that only ever held
			// "stopped"; drop once every install has rewritten its records.
			LastStopReason string `json:"lastStopReason"`
		}
		if err := json.Unmarshal(v, &decoded); err != nil || decoded.SessionKey == "" {
			return liveStateRecord{}, false
		}
		return liveStateRecord{
			SessionKey:    decoded.SessionKey,
			StoppedByCode: decoded.StoppedByCode || decoded.LastStopReason != "",
		}, true
	}
	return liveStateRecord{SessionKey: string(v)}, true
}

func encodeLiveStateRecord(rec liveStateRecord) ([]byte, error) {
	return json.Marshal(rec)
}
