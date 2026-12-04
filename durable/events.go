package durable

import (
	"errors"

	"github.com/avienor/durable-agent/model"
)

// Event is what a run reports to the frontend that has its conversation
// open, on the conversation's Events channel. Each event is sent after the
// commit that holds what it reports.
type Event interface{ isEvent() }

type (
	// AttemptStarted reports that an attempt is about to send its request.
	// Attempt counts from 1 in each turn; a later one is a retry.
	AttemptStarted struct{ Turn, Attempt int }
	// Text is a delta the model wrote, committed as the Seq-th of attempt
	// Attempt of turn Turn of run Run. Turn and Attempt count as in
	// AttemptStarted, and as Read lists them, so a Read whose attempt has a
	// Seq at least this one already holds the delta.
	Text struct {
		Delta                   model.TextDelta
		Run, Turn, Attempt, Seq int
	}
	// CallStarted reports that a tool call is about to run. Execution is 1,
	// and 2 and on when a crash or a Close cut the call off and it runs again.
	CallStarted struct {
		Call      model.ToolCall
		Execution int
	}
	// CallOutput is output a running call wrote. It is all of it, while only
	// a bounded part is stored and read by the model.
	CallOutput struct{ CallID, Text string }
	CallEnded  struct{ Result model.ToolResultMessage }
	// InputQueued reports an input that waits on the run going on.
	InputQueued struct {
		Input   InputID
		Text    string
		Compact bool
	}
	InputJoined struct{ Input InputID }
	// InputDropped reports an input that was never sent: the run failed or
	// was aborted before it joined.
	InputDropped struct{ Input InputID }
	// Compacting reports that a request for a summary is about to be sent.
	// Attempt counts from 1; a later one is a retry.
	Compacting struct {
		Attempt int
		Reason  CompactionReason
	}
	// Compacted reports a summary that later requests send in place of the
	// turns it covers.
	Compacted struct{ Summary string }
	// RunAnswered reports that the model finished an answer, which ends the
	// run. A run that only compacted ends with it once the summary is stored.
	RunAnswered struct{}
	RunFailed   struct {
		Failure string
		Kind    FailureKind
	}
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
func (Compacting) isEvent()     {}
func (Compacted) isEvent()      {}
func (RunAnswered) isEvent()    {}
func (RunFailed) isEvent()      {}
func (RunAborted) isEvent()     {}

// InputID names an input Send stored. Other packages can compare one with
// another, but not read it.
type InputID struct{ n int64 }

type FailureKind int

const (
	FailureOther      FailureKind = iota
	FailureUsageLimit             // the plan's usage ran out
)

var failureKinds = map[FailureKind]string{FailureUsageLimit: "usage_limit"}

func failureKind(err error) FailureKind {
	if errors.Is(err, model.ErrUsageLimit) {
		return FailureUsageLimit
	}
	return FailureOther
}

func failed(err error) RunFailed {
	return RunFailed{Failure: err.Error(), Kind: failureKind(err)}
}
