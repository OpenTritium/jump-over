package store

import (
	"errors"
	"testing"
	"time"

	"github.com/OpenTritium/jump-over/internal/config"
	"github.com/OpenTritium/jump-over/internal/model"
)

func TestRetentionHasIndependentReplayAndGap(t *testing.T) {
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxEvents = 3
	database, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Error(err)
		}
	})
	session := model.Session{ID: "s1", State: "open"}
	if err := database.Commit(Commit{Session: &session}); err != nil {
		t.Fatal(err)
	}
	for index := range 7 {
		event := model.Event{SessionID: "s1", Type: "operation.output", Text: time.Unix(int64(index), 0).String()}
		if err := database.Commit(Commit{Event: &event}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := database.Events("s1", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Gap || first.OldestCursor != 5 || len(first.Events) != 3 || first.NextCursor != 7 {
		t.Fatalf("unexpected retention page: %+v", first)
	}
	second, err := database.Events("s1", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Events) != 3 || second.Events[0].Sequence != first.Events[0].Sequence {
		t.Fatalf("another reader consumed events: %+v", second)
	}
	after, err := database.Events("s1", 6, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Events) != 1 || after.Events[0].Sequence != 7 || after.Gap {
		t.Fatalf("incorrect cursor replay: %+v", after)
	}
}

func TestRequestIdentityRejectsChangedPayload(t *testing.T) {
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := database.Close(); err != nil {
			t.Error(err)
		}
	}()
	session := model.Session{ID: "s1", State: "busy"}
	operation := model.Operation{ID: "o1", SessionID: "s1", State: "running", RequestID: "r1"}
	if err := database.Commit(Commit{Session: &session, Operation: &operation, RequestHash: "original"}); err != nil {
		t.Fatal(err)
	}
	previous, err := database.Request("s1", "r1", "original")
	if err != nil {
		t.Fatal(err)
	}
	if previous == nil || previous.ID != "o1" {
		t.Fatalf("duplicate request did not find original: %+v", previous)
	}
	_, err = database.Request("s1", "r1", "changed")
	var failure *model.Error
	if !errors.As(err, &failure) || failure.Code != "REQUEST_CONFLICT" {
		t.Fatalf("expected request conflict, got %v", err)
	}
}

func TestRestartInvalidatesShellAndUnknownWork(t *testing.T) {
	cfg, err := config.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	database, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := database.Close(); err != nil {
			t.Error(err)
		}
	}()
	session := model.Session{ID: "s1", State: "busy", ActiveOperationID: "o1", Context: &model.ShellContext{CWD: "/srv/work", User: "root", UID: "0"}}
	operation := model.Operation{ID: "o1", SessionID: "s1", State: "running"}
	if err := database.Commit(Commit{Session: &session, Operation: &operation}); err != nil {
		t.Fatal(err)
	}
	if err := database.Recover(); err != nil {
		t.Fatal(err)
	}
	closed, err := database.Session("s1")
	if err != nil {
		t.Fatal(err)
	}
	if closed.State != "closed" || closed.Context != nil || closed.LastKnownContext == nil || closed.LastKnownContext.CWD != "/srv/work" || closed.ActiveOperationID != "" {
		t.Fatalf("shell context was not invalidated: %+v", closed)
	}
	unknown, err := database.Operation("s1", "o1")
	if err != nil {
		t.Fatal(err)
	}
	if unknown.State != "unknown" || unknown.ExitCode != nil {
		t.Fatalf("lost work was reported as completed: %+v", unknown)
	}
}
