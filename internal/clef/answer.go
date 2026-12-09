package clef

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/asheswook/topictree/internal/tree"
)

// Code is the upstream DomainError code (HTTP 503) for every Clef failure.
const Code = "clef_unavailable"

// Answer validation errors. Upstream raises both as Code with the messages
// "Classifier returned an invalid answer" and "Classifier returned an invalid
// choice".
var (
	ErrInvalidAnswer = errors.New("clef: invalid answer")
	ErrInvalidChoice = errors.New("clef: invalid choice")
)

// ParseAnswer validates a raw Clef response like rawClef: the response must
// have answers.context with type "choice", a string choice, a confidence in
// [0, 1] and a probabilities record of numbers in [0, 1] (other keys are
// ignored, as are "__proto__" keys, which zod skips). The choice and every
// probability key must be "uncertain" or one of req's options.
//
// The returned MS is zero; the caller measures the call. Probabilities is a Go
// map, so it does not keep the answer's key order.
func ParseAnswer(data []byte, req tree.ClefRequest) (tree.ClefRaw, error) {
	raw, err := decodeAnswer(data)
	if err != nil {
		return tree.ClefRaw{}, fmt.Errorf("%w: %v", ErrInvalidAnswer, err)
	}
	options := map[string]bool{"uncertain": true}
	for _, c := range req.Candidates {
		options[c.Option] = true
	}
	if !options[raw.Choice] {
		return tree.ClefRaw{}, fmt.Errorf("%w: %q", ErrInvalidChoice, raw.Choice)
	}
	for k := range raw.Probabilities {
		if !options[k] {
			return tree.ClefRaw{}, fmt.Errorf("%w: probability for %q", ErrInvalidChoice, k)
		}
	}
	return raw, nil
}

func decodeAnswer(data []byte) (tree.ClefRaw, error) {
	root, err := object(data)
	if err != nil {
		return tree.ClefRaw{}, err
	}
	answers, err := object(root["answers"])
	if err != nil {
		return tree.ClefRaw{}, fmt.Errorf("answers: %w", err)
	}
	ctx, err := object(answers["context"])
	if err != nil {
		return tree.ClefRaw{}, fmt.Errorf("answers.context: %w", err)
	}
	var kind, choice string
	if err := value(ctx["type"], &kind); err != nil || kind != "choice" {
		return tree.ClefRaw{}, fmt.Errorf(`type: want "choice"`)
	}
	if err := value(ctx["choice"], &choice); err != nil {
		return tree.ClefRaw{}, fmt.Errorf("choice: %w", err)
	}
	confidence, err := unit(ctx["confidence"])
	if err != nil {
		return tree.ClefRaw{}, fmt.Errorf("confidence: %w", err)
	}
	probs, err := object(ctx["probabilities"])
	if err != nil {
		return tree.ClefRaw{}, fmt.Errorf("probabilities: %w", err)
	}
	out := make(map[string]float64, len(probs))
	for k, v := range probs {
		p, err := unit(v)
		if err != nil {
			return tree.ClefRaw{}, fmt.Errorf("probabilities[%q]: %w", k, err)
		}
		out[k] = p
	}
	return tree.ClefRaw{Choice: choice, Confidence: confidence, Probabilities: out}, nil
}

// object decodes a JSON object, dropping the "__proto__" key as zod does.
func object(data json.RawMessage) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := value(data, &m); err != nil {
		return nil, err
	}
	delete(m, "__proto__")
	return m, nil
}

// value decodes a present, non-null JSON value of v's type.
func value(data json.RawMessage, v any) error {
	if data == nil {
		return errors.New("required")
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New("unexpected null")
	}
	return json.Unmarshal(data, v)
}

func unit(data json.RawMessage) (float64, error) {
	var x float64
	if err := value(data, &x); err != nil {
		return 0, err
	}
	if x < 0 || x > 1 {
		return 0, fmt.Errorf("%v not in [0, 1]", x)
	}
	return x, nil
}
