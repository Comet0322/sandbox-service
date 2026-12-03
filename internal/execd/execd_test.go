package execd

import (
	"strings"
	"testing"
)

func TestParseEvents(t *testing.T) {
	stream := `{"type":"init","text":"abc"}

data: {"type":"stdout","text":"hello\n"}

{"type":"stderr","text":"warn\n"}
{"type":"execution_complete","exit_code":0}
`
	r, err := ParseEvents(strings.NewReader(stream))
	if err != nil || r.ExitCode != 0 || r.Stdout != "hello\n" || r.Stderr != "warn\n" {
		t.Fatalf("%v %+v", err, r)
	}
	r, err = ParseEvents(strings.NewReader(`{"type":"error","error":{"ename":"CommandExecError","evalue":"3"},"exit_code":3}`))
	if err != nil || r.ExitCode != 3 {
		t.Fatalf("%v %+v", err, r)
	}
	if _, err := ParseEvents(strings.NewReader(`{"type":"stdout","text":"x"}`)); err == nil {
		t.Fatal("a stream without a result passed")
	}
}
