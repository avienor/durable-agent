package durable

import (
	"errors"

	"github.com/avienor/iona/internal/model"
)

// Event is what a run reports to the frontend that has its conversation
// open, on the conversation's Events channel. Each event is sent after the
// commit that holds what it reports. The kinds below are the only ones:
// isEvent is unexported, so no other package can add one. Every field can be
// compared, so a test can compare events with reflect.DeepEqual.
type Event interface{ isEvent() }

type (
	// AttemptStarted reports that an attempt is about to send its request.
	// Attempt counts from 1 in each turn; a later one is a retry.
	AttemptStarted struct{ Turn, Attempt int }
	// Text is a piece of the model's answer.
	Text struct{ Delta model.TextDelta }
	// CallStarted reports that a tool call is about to run. Execution is 1,
	// and 2 and on when a crash or a Close cut the call off and it runs again.
	CallStarted struct {
		Call      model.ToolCall
		Execution int
	}
	// CallOutput is output a running call wrote. It is all of it, while only
	// a bounded part is stored and read by the model.
	CallOutput struct{ CallID, Text string }
	// CallEnded is a call's result, as the model reads it.
	CallEnded struct{ Result model.ToolResultMessage }
	// InputQueued reports an input that waits on the run going on. It
	// holds the text, which a frontend that did not send it lacks.
	InputQueued struct {
		Input InputID
		Text  string
	}
	// InputJoined reports that an input became part of a run's history.
	InputJoined struct{ Input InputID }
	// InputDropped reports an input that was never sent: the run ended
	// without an answer before it joined.
	InputDropped struct{ Input InputID }
	// RunAnswered reports that the model finished an answer, which ends the
	// run.
	RunAnswered struct{}
	// RunFailed reports that the run ended with an error.
	RunFailed struct {
		Failure string
		Kind    FailureKind
	}
	// RunAborted reports that the run ended because the user stopped it.
	RunAborted struct{}
)

func (AttemptStarted) isEvent() {}
func (Text) isEvent()           {}
func (CallStarted) isEvent()    {}
func (CallOutput) isEvent()     {}
func (CallEnded) isEvent()      {}
func (InputQueued) isEvent()    {}
func (InputJoined) isEvent()    {}
func (InputDropped) isEvent()   {}
func (RunAnswered) isEvent()    {}
func (RunFailed) isEvent()      {}
func (RunAborted) isEvent()     {}

// InputID names an input Send stored. Other packages can compare one with
// another, but not read it.
type InputID struct{ n int64 }

// FailureKind says whether a failure needs advice the frontend can give.
type FailureKind int

const (
	FailureOther      FailureKind = iota
	FailureUsageLimit             // the plan's usage ran out
)

// failureKinds names each kind but FailureOther as attempts.failure_kind
// stores it.
var failureKinds = map[FailureKind]string{FailureUsageLimit: "usage_limit"}

// failureKind returns the kind of failure err is.
func failureKind(err error) FailureKind {
	if errors.Is(err, model.ErrUsageLimit) {
		return FailureUsageLimit
	}
	return FailureOther
}

// failed returns the event for a run that ended with err.
func failed(err error) RunFailed {
	return RunFailed{Failure: err.Error(), Kind: failureKind(err)}
}
