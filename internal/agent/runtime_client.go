package agent

import (
	"context"
	"io"
)

const (
	RuntimeRemote    = "remote"
	RuntimeInProcess = "inprocess"
)

type RuntimeClient interface {
	Send(context.Context, Command) (Decision, error)
	State(context.Context, string) (RuntimeState, error)
	CommandState(context.Context, string) (CommandState, error)
	Reconcile(context.Context, string) (CommandState, error)
	Lifecycle(context.Context, string, int64) ([]LifecycleEvent, error)
	Messages(context.Context, string) ([]Message, error)
	Permission(context.Context, string, string, PermissionDecision) (bool, error)
	Events(context.Context, string) (io.ReadCloser, error)
}

var _ RuntimeClient = (*Runtime)(nil)

func (s *Service) runtimeFor(ctx context.Context, conversation string) (RuntimeClient, error) {
	if s.InProcess == nil {
		return s.Runtime, nil
	}
	var mode string
	err := s.Store.DB.QueryRowContext(ctx, "SELECT runtime_mode FROM workspace_conversation WHERE conversation_id=?", conversation).Scan(&mode)
	if err != nil {
		return nil, notFound(err)
	}
	if mode == RuntimeInProcess {
		return s.InProcess, nil
	}
	return s.Runtime, nil
}

type replayRuntime interface {
	EventsAfter(context.Context, string, int64) (io.ReadCloser, error)
}

func (s *Service) LoadMessages(ctx context.Context, detail *ConversationDetail) error {
	if len(detail.Runs) == 0 {
		return nil
	}
	run := detail.Runs[len(detail.Runs)-1]
	runtime, err := s.runtimeFor(ctx, run.ConversationID)
	if err != nil {
		return err
	}
	detail.Messages, err = runtime.Messages(ctx, run.ID)
	if err != nil {
		return err
	}
	if _, ok := runtime.(replayRuntime); ok {
		var seq int64
		if count := len(detail.Messages); count > 0 {
			seq = detail.Messages[count-1].Sequence
		}
		detail.StreamAfter = &seq
	}
	return nil
}

func (s *Service) AuthorizeRemote(ctx context.Context, run string) error {
	if s.InProcess == nil {
		return nil
	}
	if !validText(run, 64) {
		return ErrInvalid
	}
	var mode string
	err := s.Store.DB.QueryRowContext(ctx, `SELECT c.runtime_mode FROM workspace_conversation c
      JOIN agent_run r ON r.conversation_id=c.conversation_id WHERE r.run_id=?`, run).Scan(&mode)
	if err != nil {
		return notFound(err)
	}
	if mode != RuntimeRemote {
		return ErrForbidden
	}
	return nil
}
