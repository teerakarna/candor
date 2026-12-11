package llm

import (
	"bytes"
	"testing"
)

func TestReadResponse(t *testing.T) {
	atLimit := bytes.Repeat([]byte("a"), MaxResponseBytes)
	got, err := ReadResponse(bytes.NewReader(atLimit))
	if err != nil || len(got) != MaxResponseBytes {
		t.Errorf("a response at the limit: got %d bytes, err %v", len(got), err)
	}

	overLimit := bytes.Repeat([]byte("a"), MaxResponseBytes+1)
	if _, err := ReadResponse(bytes.NewReader(overLimit)); err == nil {
		t.Error("a response over the limit was accepted")
	}
}
