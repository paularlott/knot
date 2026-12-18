package hostalias

import (
	"reflect"
	"testing"
)

func TestRewrite(t *testing.T) {
	m := map[string]string{"192.168.8.18": "host.containers.internal", "fd00::18": "host.containers.internal"}
	for in, want := range map[string]string{
		"http://192.168.8.18:3000":              "http://host.containers.internal:3000",
		"https://192.168.8.18/agents/a.zip?x=1": "https://host.containers.internal/agents/a.zip?x=1",
		"192.168.8.18:3010":                     "host.containers.internal:3010",
		"192.168.8.18":                          "host.containers.internal",
		"[fd00::18]:3010":                       "host.containers.internal:3010",
		"https://[fd00::18]":                    "https://host.containers.internal",
		"10.0.0.5:3010":                         "10.0.0.5:3010",
		"https://knot.example.com":              "https://knot.example.com",
		"192.168.8.180:3010":                    "192.168.8.180:3010",
	} {
		if got := Rewrite(in, m); got != want {
			t.Errorf("Rewrite(%q) = %q, want %q", in, got, want)
		}
	}
	if got := Rewrite("192.168.8.18:3010", nil); got != "192.168.8.18:3010" {
		t.Errorf("Rewrite with no map = %q", got)
	}
}

func TestEncodeParse(t *testing.T) {
	m := map[string]string{"192.168.8.18": "host.containers.internal", "fd00::18": "host.containers.internal"}
	s := Encode(m)
	if s != "192.168.8.18=host.containers.internal,fd00::18=host.containers.internal" {
		t.Errorf("Encode = %q", s)
	}
	if got := Parse(s); !reflect.DeepEqual(got, m) {
		t.Errorf("Parse(Encode) = %v", got)
	}
	if got := Parse(" ,bad,=x,y=, a=b "); !reflect.DeepEqual(got, map[string]string{"a": "b"}) {
		t.Errorf("Parse(malformed) = %v", got)
	}
	if got := Parse(""); len(got) != 0 {
		t.Errorf("Parse(empty) = %v", got)
	}
}
