package gateway

import (
	"net/http/httptest"
	"testing"
)

func TestParseRoute(t *testing.T) {
	cases := []struct {
		path, header string
		want         route
		ok           bool
	}{
		{"/sandboxes/sbxabc/port/44772/command", "", route{"sbxabc", 44772, "/command"}, true},
		{"/sandboxes/sbxabc/port/3000", "", route{"sbxabc", 3000, "/"}, true},
		{"/sbxabc/3000/a/b", "", route{"sbxabc", 3000, "/a/b"}, true},
		{"/ping", "sbx-with-dash-44772", route{"sbx-with-dash", 44772, "/ping"}, true},
		{"/nothing", "", route{}, false},
		{"/sandboxes/x/port/notaport/a", "", route{}, false},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", c.path, nil)
		if c.header != "" {
			r.Header.Set(IngressHeader, c.header)
		}
		got, ok := parseRoute(r)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("%s %s: got %+v %v, want %+v %v", c.path, c.header, got, ok, c.want, c.ok)
		}
	}
}
