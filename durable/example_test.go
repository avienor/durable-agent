package durable_test

import (
	"context"
	"fmt"
	"os"

	"github.com/avienor/durable-agent/durable"
	"github.com/avienor/durable-agent/model"
)

// echo is a Model that answers every request with "pong".
type echo struct{}

func (echo) Turn(ctx context.Context, req model.Request, onText func(model.TextDelta) error) (model.Message, error) {
	if err := onText(model.TextDelta{Text: "pong"}); err != nil {
		return model.Message{}, err
	}
	return model.Message{
		Role:       model.RoleAssistant,
		Content:    []model.Part{model.Text{Text: "pong"}},
		StopReason: model.Stop,
		Model:      "echo",
	}, nil
}

func Example() {
	dir, err := os.MkdirTemp("", "durable-example")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(dir)

	h, err := durable.Open(dir, echo{}, durable.Config{Dir: dir})
	if err != nil {
		panic(err)
	}
	defer h.Close()

	c, err := h.Open(context.Background(), durable.ID{}, "echo", "")
	if err != nil {
		panic(err)
	}
	defer c.Close()

	if _, err := c.Send(durable.Input{Text: "ping"}); err != nil {
		panic(err)
	}
	for ev := range c.Events() {
		switch ev := ev.(type) {
		case durable.Text:
			fmt.Print(ev.Delta.Text)
		case durable.RunAnswered:
			fmt.Println()
			return
		}
	}
	// Output: pong
}
