package watch

import (
	"os"
	"os/exec"
	"strings"
)

// Git returns a git command as recue runs every one: without the caller's GIT_* variables, so none points it
// at another repository, with no optional locks or prompts, and with no lazy fetch, so a partial clone never
// fetches a missing object.
func Git(args ...string) *exec.Cmd {
	cmd := exec.Command("git", args...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1")
	return cmd
}
