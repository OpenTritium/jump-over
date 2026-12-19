package store

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/model"
)

var (
	sessionsBucket   = []byte("sessions")
	sessionKey       = []byte("session")
	operationsBucket = []byte("operations")
	requestsBucket   = []byte("requests")
	eventsBucket     = []byte("events")
	eventBytesKey    = []byte("event_bytes")
)

type Store struct {
	db        *bolt.DB
	maxEvents int
	maxBytes  uint64
}

type requestRecord struct {
	Hash        string `json:"hash"`
	OperationID string `json:"operation_id"`
}

func Open(cfg config.Config) (*Store, error) {
	if err := cfg.Prepare(); err != nil {
		return nil, err
	}
	db, err := bolt.Open(cfg.Database, 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, fmt.Errorf("open state database: %w", err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(sessionsBucket)
		return err
	}); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize state database: %w", err)
	}
	return &Store{db: db, maxEvents: cfg.MaxEvents, maxBytes: uint64(cfg.MaxOutputBytes)}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Commit describes one atomic state change persisted for a session.
type Commit struct {
	Session     *model.Session
	Operation   *model.Operation
	Event       *model.Event
	RequestHash string
}

func (s *Store) Commit(change Commit) error {
	session, operation, event := change.Session, change.Operation, change.Event
	return s.db.Update(func(tx *bolt.Tx) error {
		var id string
		switch {
		case session != nil:
			id = session.ID
		case operation != nil:
			id = operation.SessionID
		case event != nil:
			id = event.SessionID
		default:
			return model.Errorf("INVALID_ARGUMENT", "empty state transaction")
		}
		bucket, err := tx.Bucket(sessionsBucket).CreateBucketIfNotExists([]byte(id))
		if err != nil {
			return err
		}
		if session != nil {
			data, err := json.Marshal(session)
			if err != nil {
				return err
			}
			if err := bucket.Put(sessionKey, data); err != nil {
				return err
			}
		}
		if operation != nil {
			operations, err := bucket.CreateBucketIfNotExists(operationsBucket)
			if err != nil {
				return err
			}
			data, err := json.Marshal(operation)
			if err != nil {
				return err
			}
			if err := operations.Put([]byte(operation.ID), data); err != nil {
				return err
			}
			if change.RequestHash != "" && operation.RequestID != "" {
				requests, err := bucket.CreateBucketIfNotExists(requestsBucket)
				if err != nil {
					return err
				}
				record, err := json.Marshal(requestRecord{Hash: change.RequestHash, OperationID: operation.ID})
				if err != nil {
					return err
				}
				if err := requests.Put([]byte(operation.RequestID), record); err != nil {
					return err
				}
			}
		}
		if event == nil {
			return nil
		}
		return s.appendEvent(bucket, event)
	})
}

func (s *Store) appendEvent(bucket *bolt.Bucket, event *model.Event) error {
	events, err := bucket.CreateBucketIfNotExists(eventsBucket)
	if err != nil {
		return err
	}
	sequence, err := events.NextSequence()
	if err != nil {
		return err
	}
	event.Sequence = sequence
	if event.At.IsZero() {
		event.At = time.Now().UTC()
	}
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if err := events.Put(sequenceKey(sequence), data); err != nil {
		return err
	}
	var retained uint64
	if previous := bucket.Get(eventBytesKey); len(previous) == 8 {
		retained = binary.BigEndian.Uint64(previous)
	}
	retained += uint64(len(data))
	cursor := events.Cursor()
	key, value := cursor.First()
	count := sequence - binary.BigEndian.Uint64(key) + 1
	for ; key != nil && (count > uint64(s.maxEvents) || retained > s.maxBytes); key, value = cursor.First() {
		// Retain at least the latest event, even if its metadata exceeds the quota.
		if binary.BigEndian.Uint64(key) == sequence {
			break
		}
		retained -= uint64(len(value))
		count--
		if err := cursor.Delete(); err != nil {
			return err
		}
	}
	return bucket.Put(eventBytesKey, sequenceKey(retained))
}

func sequenceKey(sequence uint64) []byte {
	key := make([]byte, 8)
	binary.BigEndian.PutUint64(key, sequence)
	return key
}

func (s *Store) Session(id string) (model.Session, error) {
	var session model.Session
	err := s.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(sessionsBucket).Bucket([]byte(id))
		if bucket == nil || bucket.Get(sessionKey) == nil {
			return model.Errorf("NOT_FOUND", "session %q does not exist", id)
		}
		return json.Unmarshal(bucket.Get(sessionKey), &session)
	})
	return session, err
}

func (s *Store) Sessions() ([]model.Session, error) {
	result := make([]model.Session, 0)
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(sessionsBucket).ForEach(func(key, value []byte) error {
			if value != nil {
				return nil
			}
			bucket := tx.Bucket(sessionsBucket).Bucket(key)
			data := bucket.Get(sessionKey)
			if data == nil {
				return nil
			}
			var session model.Session
			if err := json.Unmarshal(data, &session); err != nil {
				return err
			}
			result = append(result, session)
			return nil
		})
	})
	return result, err
}

func (s *Store) Operation(sessionID, operationID string) (model.Operation, error) {
	var operation model.Operation
	err := s.db.View(func(tx *bolt.Tx) error {
		session := tx.Bucket(sessionsBucket).Bucket([]byte(sessionID))
		if session == nil {
			return model.Errorf("NOT_FOUND", "session %q does not exist", sessionID)
		}
		operations := session.Bucket(operationsBucket)
		if operations == nil || operations.Get([]byte(operationID)) == nil {
			return model.Errorf("NOT_FOUND", "operation %q does not exist in session %q", operationID, sessionID)
		}
		return json.Unmarshal(operations.Get([]byte(operationID)), &operation)
	})
	return operation, err
}

func (s *Store) Request(sessionID, requestID, hash string) (*model.Operation, error) {
	if requestID == "" {
		return nil, nil
	}
	var operationID string
	err := s.db.View(func(tx *bolt.Tx) error {
		session := tx.Bucket(sessionsBucket).Bucket([]byte(sessionID))
		if session == nil {
			return nil
		}
		requests := session.Bucket(requestsBucket)
		if requests == nil {
			return nil
		}
		data := requests.Get([]byte(requestID))
		if data == nil {
			return nil
		}
		var record requestRecord
		if err := json.Unmarshal(data, &record); err != nil {
			return err
		}
		if record.Hash != hash {
			return model.Errorf("REQUEST_CONFLICT", "request_id %q already belongs to a different operation", requestID)
		}
		operationID = record.OperationID
		return nil
	})
	if err != nil || operationID == "" {
		return nil, err
	}
	operation, err := s.Operation(sessionID, operationID)
	return &operation, err
}

func (s *Store) Events(sessionID string, after uint64, limit int) (model.EventPage, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	page := model.EventPage{Events: make([]model.Event, 0), NextCursor: after}
	err := s.db.View(func(tx *bolt.Tx) error {
		session := tx.Bucket(sessionsBucket).Bucket([]byte(sessionID))
		if session == nil {
			return model.Errorf("NOT_FOUND", "session %q does not exist", sessionID)
		}
		events := session.Bucket(eventsBucket)
		if events == nil {
			return nil
		}
		cursor := events.Cursor()
		first, _ := cursor.First()
		if first == nil {
			return nil
		}
		page.OldestCursor = binary.BigEndian.Uint64(first)
		page.Gap = page.OldestCursor > 1 && after < page.OldestCursor-1
		key, value := cursor.Seek(sequenceKey(after))
		if key != nil && binary.BigEndian.Uint64(key) == after {
			key, value = cursor.Next()
		}
		for ; key != nil && len(page.Events) < limit; key, value = cursor.Next() {
			var event model.Event
			if err := json.Unmarshal(value, &event); err != nil {
				return err
			}
			page.Events = append(page.Events, event)
			page.NextCursor = event.Sequence
		}
		return nil
	})
	return page, err
}

func (s *Store) Recover() error {
	sessions, err := s.Sessions()
	if err != nil {
		return err
	}
	for _, session := range sessions {
		if session.State == "closed" {
			continue
		}
		now := time.Now().UTC()
		session.State = "closed"
		session.CloseReason = "daemon_restarted"
		session.ClosedAt = &now
		session.LastKnownContext = session.Context
		session.Context = nil
		session.Notice = "Daemon restarted. The previous shell cannot be restored from local records. Open a new session and verify cwd and identity; unfinished remote work may still be running."
		var unfinished []model.Operation
		if err := s.db.View(func(tx *bolt.Tx) error {
			bucket := tx.Bucket(sessionsBucket).Bucket([]byte(session.ID)).Bucket(operationsBucket)
			if bucket == nil {
				return nil
			}
			return bucket.ForEach(func(_, value []byte) error {
				var operation model.Operation
				if err := json.Unmarshal(value, &operation); err != nil {
					return err
				}
				if !operation.Terminal() {
					unfinished = append(unfinished, operation)
				}
				return nil
			})
		}); err != nil {
			return err
		}
		for _, operation := range unfinished {
			operation.State = "unknown"
			operation.FinishedAt = &now
			operation.Notice = "Transport ownership was lost. Inspect the remote machine before retrying; the command is not replayed."
			event := model.Event{SessionID: session.ID, OperationID: operation.ID, Type: "operation.unknown", Operation: &operation}
			if err := s.Commit(Commit{Operation: &operation, Event: &event}); err != nil {
				return err
			}
		}
		session.ActiveOperationID = ""
		event := model.Event{SessionID: session.ID, Type: "session.closed", Session: &session}
		if err := s.Commit(Commit{Session: &session, Event: &event}); err != nil {
			return err
		}
	}
	return nil
}
