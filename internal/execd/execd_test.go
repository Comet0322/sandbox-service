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

func TestConfirmedCommandFailure(t *testing.T) {
	const interrupt = `{"type":"error","error":{"ename":"CommandExecError","evalue":"-1","traceback":["signal: terminated"],"exit_code":-1}}`
	const complete = `{"type":"execution_complete","exit_code":0}`
	const wait = `{"type":"error","error":{"ename":"CommandExecError","evalue":"2","traceback":["exit status 2"],"exit_code":2}}`
	const warning = `{"type":"stderr","text":"extra"}`
	for _, tc := range []struct {
		stream        string
		term, waiting bool
		exit          int
	}{
		{interrupt, true, false, 1},
		{wait, false, true, 1},
		{interrupt + "\n" + complete, false, false, 0},
		{complete + "\n" + interrupt, false, false, 0},
		{strings.Replace(interrupt, `"type":"error"`, `"type":"error","exit_code":0`, 1), false, false, 0},
		{warning + "\n" + wait, false, false, 1},
		{wait + "\n" + warning, false, false, 1},
		{strings.Replace(interrupt, "terminated", "killed", 1), false, false, 1},
	} {
		r, err := ParseEvents(strings.NewReader(tc.stream))
		if err != nil || r.ExitCode != tc.exit || r.CommandFailed(-1, "signal: terminated") != tc.term || r.CommandFailed(2, "exit status 2") != tc.waiting {
			t.Errorf("wrong command outcome for %s: %+v %v", tc.stream, r, err)
		}
	}
}
