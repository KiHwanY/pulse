package metric

import (
	"strings"
	"testing"
)

func TestValidContainerName(t *testing.T) {
	for name, want := range map[string]bool{
		"web": true, "shop-web-1": true, "A.b_c-1": true, "0a": true, strings.Repeat("a", 255): true,
		"": false, "a": false, "-web": false, ".web": false, "a b": false, "a/b": false, "웹": false, "a\n": false, strings.Repeat("a", 256): false,
	} {
		if got := ValidContainerName(name); got != want {
			t.Errorf("ValidContainerName(%q) = %v", name, got)
		}
	}
}

func TestContainerFailed(t *testing.T) {
	for _, tt := range []struct {
		state string
		code  int
		want  bool
	}{{"exited", 0, false}, {"exited", 143, false}, {"exited", 1, true}, {"exited", 137, true}, {"exited", -1, true}, {"running", 1, false}, {"dead", 1, false}} {
		if got := (Container{State: tt.state, ExitCode: tt.code}).Failed(); got != tt.want {
			t.Errorf("%s(%d) = %v", tt.state, tt.code, got)
		}
	}
}
