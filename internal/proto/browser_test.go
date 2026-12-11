package proto

import (
	"strings"
	"testing"
)

func TestValidateBrowser(t *testing.T) {
	good := []Request{
		{Op: OpBrowser},
		{Op: OpBrowser, URL: "https://example.org", Flags: []string{"--incognito"}, Fresh: true, Env: []string{"PATH=/bin"}},
		{Op: OpBrowserStop},
	}
	for _, r := range good {
		if err := r.Validate(); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
	}
	bad := []Request{
		{Op: OpBrowser, URL: "--remote-debugging-port=1"},
		{Op: OpBrowser, URL: "https://a\nb"},
		{Op: OpBrowser, Flags: []string{"https://example.org"}},
		{Op: OpBrowser, Flags: make([]string, MaxBrowserFlags+1)},
		{Op: OpBrowser, Env: []string{"NOEQUALS"}},
	}
	for _, r := range bad {
		if err := r.Validate(); err == nil {
			t.Errorf("%+v accepted", r)
		}
	}
	if RequestLimit(OpBrowser) != MaxRunRequestBytes {
		t.Error("a browser request, which carries the environment, gets the small limit")
	}
	if !strings.Contains((Request{Op: OpBrowser, URL: "-x"}).Validate().Error(), "url") {
		t.Error("the url error does not name the url")
	}
}
