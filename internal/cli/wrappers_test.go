package cli

import (
	"slices"
	"strings"
	"testing"
)

// TestUnwrapArgv: the single-instance warning looks through env and
// other wrappers that exec their argument.
func TestUnwrapArgv(t *testing.T) {
	for in, want := range map[string]string{
		"google-chrome x":   "google-chrome x",
		"env google-chrome": "google-chrome",
		"/usr/bin/env -i -u BAR FOO=1 google-chrome --x":     "google-chrome --x",
		"env -i FOO=1 -u BAR google-chrome":                  "-u BAR google-chrome",
		"env - FOO=1 chromium":                               "chromium",
		"env -S 'chromium --a'":                              "'chromium --a'",
		"env --split-string=chromium":                        "chromium",
		"env -- code .":                                      "code .",
		"nice -n 5 nohup setsid chromium":                    "chromium",
		"timeout -s KILL 10s env A=b chromium":               "chromium",
		"stdbuf -o L google-chrome":                          "google-chrome",
		"taskset 0x3 chromium":                               "chromium",
		"chrt -b 0 chromium":                                 "chromium",
		"sh -c chromium":                                     "sh -c chromium",
		"env":                                                "env",
		"env FOO=1":                                          "env FOO=1",
		"timeout":                                            "timeout",
		"env env env env env env env env env env chromium":   "env env chromium",
		"ionice -c 3 google-chrome --user-data-dir=/tmp/x u": "google-chrome --user-data-dir=/tmp/x u",
	} {
		got := strings.Join(unwrapArgv(strings.Fields(in)), " ")
		if got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if got := unwrapArgv([]string{"env", "-S", "chromium --a", "u"}); !slices.Equal(got, []string{"chromium", "--a", "u"}) {
		t.Errorf("-S: %q", got)
	}
}

// TestWrapperOptions reads each wrapper's options as its own parser
// does.
func TestWrapperOptions(t *testing.T) {
	for in, want := range map[string]string{
		"env -iC /tmp sh -c x":                   "sh -c x",
		"env -iu FOO sh":                         "sh",
		"env -i0u FOO sh":                        "sh",
		"env -uFOO sh":                           "sh",
		"env -vS sh -c":                          "sh -c",
		"env --unset FOO --chdir /tmp A=1 sh":    "sh",
		"env --un=FOO --ch /tmp sh":              "sh",
		"env --block-signal sh":                  "sh",
		"env --block-signal=PIPE sh":             "sh",
		"env -a name sh":                         "sh",
		"env --argv0 name sh":                    "sh",
		"env --help sh":                          "env --help sh",
		"env --bogus sh":                         "env --bogus sh",
		"env -X sh":                              "env -X sh",
		"env --u FOO sh":                         "sh",
		"env A=1 -i sh":                          "-i sh",
		"env --d sh":                             "env --d sh",
		"env --deb sh":                           "sh",
		"timeout --s TERM 5 sh":                  "sh",
		"nice -5 sh":                             "sh",
		"nice --5 sh":                            "sh",
		"nice -n5 sh":                            "sh",
		"nice --adj 5 sh":                        "sh",
		"nice --adjustment=5 sh":                 "sh",
		"nohup -- sh":                            "sh",
		"nohup --help sh":                        "nohup --help sh",
		"setsid -cfw sh":                         "sh",
		"setsid --fork --wait sh":                "sh",
		"stdbuf --output L sh":                   "sh",
		"stdbuf --output=L --error 0 sh":         "sh",
		"stdbuf -oL -i0 sh":                      "sh",
		"stdbuf -o L sh":                         "sh",
		"timeout --signal TERM 5 sh":             "sh",
		"timeout -fk 3 -sKILL 5 sh":              "sh",
		"timeout --kill-after=3 --verbose 5 sh":  "sh",
		"timeout -p 5 sh":                        "sh",
		"ionice --classdata 4 sh":                "sh",
		"ionice --class 2 -n4 sh":                "sh",
		"ionice -c3 -t sh":                       "sh",
		"ionice -p 42":                           "ionice -p 42",
		"chrt --sched-runtime 5 --deadline 0 sh": "sh",
		"chrt -o sh":                             "sh",
		"chrt -r 10 sh":                          "sh",
		"chrt -m":                                "chrt -m",
		"taskset -c 0-3 sh":                      "sh",
		"taskset 0x3 sh":                         "sh",
		"taskset -p 0x3 42":                      "taskset -p 0x3 42",
	} {
		if got := strings.Join(unwrapArgv(strings.Fields(in)), " "); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]int{
		"env -iC /tmp sh -c x":     3,
		"env -vS sh -c x":          -1,
		"env --split-string=sh -c": -1,
		"exec -la name sh":         3,
		"env A=1 exec -c sh -c x":  4,
	} {
		if got := innerIndex(strings.Fields(in)); got != want {
			t.Errorf("innerIndex(%q) = %d, want %d", in, got, want)
		}
	}
}
