package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/queone/recue/internal/watch"
)

// Serve this checkout as @latest using a file proxy. No published binary or network is involved.
func candidateProxy(t *testing.T, base string) string {
	t.Helper()
	const version = "v0.99.0"
	dir := filepath.Join(base, programURL, "@v")
	write(t, filepath.Join(dir, "list"), version+"\n")
	write(t, filepath.Join(dir, version+".info"), `{"Version":"v0.99.0","Time":"2025-01-01T00:00:00Z"}`)
	root := filepath.Join("..", "..")
	mod, e := os.ReadFile(filepath.Join(root, "go.mod"))
	must(t, e)
	write(t, filepath.Join(dir, version+".mod"), string(mod))
	f, e := os.Create(filepath.Join(dir, version+".zip"))
	must(t, e)
	z := zip.NewWriter(f)
	for _, tree := range []string{"go.mod", "go.sum", "cmd", "internal"} {
		must(t, filepath.WalkDir(filepath.Join(root, tree), func(path string, d fs.DirEntry, e error) error {
			if e != nil {
				return e
			}
			if d.IsDir() || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			if !strings.HasSuffix(path, ".go") && d.Name() != "go.mod" && d.Name() != "go.sum" {
				return nil
			}
			rel, e := filepath.Rel(root, path)
			if e != nil {
				return e
			}
			w, e := z.Create(programURL + "@" + version + "/" + filepath.ToSlash(rel))
			if e != nil {
				return e
			}
			b, e := os.ReadFile(path)
			if e != nil {
				return e
			}
			_, e = w.Write(b)
			return e
		}))
	}
	must(t, z.Close())
	must(t, f.Close())
	return "file://" + base
}

// standIns puts stand-in claude and codex commands in bin. Each adds its arguments and its configuration folder to
// the log it gives, fails its add command while bin holds fail-NAME, or once when that holds "once", and codex lists bin's codex-servers file.
func standIns(t *testing.T, bin string) (log string) {
	t.Helper()
	log = filepath.Join(bin, "clients.log")
	write(t, filepath.Join(bin, "codex-servers"), "[]")
	for name, home := range map[string]string{"claude": "CLAUDE_CONFIG_DIR", "codex": "CODEX_HOME"} {
		p := filepath.Join(bin, name)
		_ = os.Remove(p)
		write(t, p, `#!/bin/sh
case "$2" in
list) while read -r line || [ -n "$line" ]; do echo "$line"; done <"`+bin+`/codex-servers"; exit 0 ;;
esac
{ printf '`+name+`'; printf '|%s' "$@"; printf '|%s\n' "${`+home+`-unset}"; } >>"`+log+`"
if [ "$2" = add ] && [ -e "`+bin+`/fail-`+name+`" ]; then
  # A file that holds "once" fails one call.
  read -r times <"`+bin+`/fail-`+name+`" && [ "$times" = once ] && /bin/rm "`+bin+`/fail-`+name+`"
  echo "no luck" >&2; exit 1
fi
`)
		must(t, os.Chmod(p, 0755))
	}
	return log
}

// clientCalls gives the stand-ins' recorded calls and clears their log.
func clientCalls(t *testing.T, log string) []string {
	t.Helper()
	b, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return nil
	}
	must(t, err)
	must(t, os.Remove(log))
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestInstallerBootstrap(t *testing.T) {
	t.Parallel()
	base, e := filepath.EvalSymlinks(t.TempDir())
	must(t, e)
	home := filepath.Join(base, "user's home")
	bin := filepath.Join(base, "bin")
	stateDir := filepath.Join(home, "my state")
	cache, e := exec.Command("go", "env", "GOCACHE").Output()
	must(t, e)
	gobin, e := exec.LookPath("go")
	must(t, e)
	must(t, os.MkdirAll(bin, 0700))
	must(t, os.Symlink(gobin, filepath.Join(bin, "go")))
	log := standIns(t, bin)
	claude, codex := filepath.Join(home, "Claude conf"), filepath.Join(home, "Codex conf")
	// Install leaves the client's settings alone, a hook that names recue included.
	cfg := filepath.Join(claude, "settings.json")
	settings := `{"disableAllHooks":true,"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/old/bin/recue hook claude"},{"type":"command","command":"keep-me"}]}]}}`
	write(t, cfg, settings)
	must(t, os.Chmod(cfg, 0640))
	// Dependencies come from the local module cache, which serves as a file proxy.
	modcache, e := exec.Command("go", "env", "GOMODCACHE").Output()
	must(t, e)
	proxy := candidateProxy(t, filepath.Join(base, "proxy")) + ",file://" + filepath.Join(strings.TrimSpace(string(modcache)), "cache", "download")
	env := []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin", "GOCACHE=" + strings.TrimSpace(string(cache)), "GOBIN=" + bin, "GOPROXY=" + proxy, "GOSUMDB=off", "GOFLAGS=-modcacherw", "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "RECUE_GRACE=30s"}
	folders := []string{"RECUE_STATE=" + stateDir, "CLAUDE_CONFIG_DIR=" + claude, "CODEX_HOME=" + codex}
	run := func(input string, extra []string, args ...string) (string, error) {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = home
		cmd.Env = append(append([]string{}, env...), extra...)
		cmd.Stdin = strings.NewReader(input)
		b, e := cmd.CombinedOutput()
		return string(b), e
	}
	binary := filepath.Join(bin, "recue")
	prompt := func(current string) string {
		return "Watch interactive sessions, on or off? On reads past and future sessions anywhere, and their evidence " +
			"can go to judge calls. [Enter keeps " + current + "] "
	}
	out, e := run("", folders, gobin, "run", programURL+"/cmd/recue@latest", "install")
	if e != nil || !strings.Contains(out, prompt("off")) || !strings.Contains(out, "codex runs recue with each new session") ||
		strings.Contains(out, "Started the watch service") || !strings.Contains(out, "Observation is off. Run recue install and answer on to start it.") {
		t.Fatalf("bootstrap: %v %s", e, out)
	}
	out, e = run("", nil, binary, "-v")
	if e != nil || strings.TrimSpace(out) != "recue v"+programVersion {
		t.Fatal(out, e)
	}
	// AT7: each entry binds the three variables to absolute paths, and nothing else.
	args := func(client, flag, home string) string {
		vars := ""
		for _, kv := range []string{folders[1], folders[2], folders[0]} {
			vars += "|" + flag + "|" + kv
		}
		return client + "|mcp|add" + map[string]string{"claude": "|-s|user"}[client] + vars + "|--|recue|" + binary + "|mcp|" + home
	}
	want := []string{args("claude", "-e", claude), args("codex", "--env", codex)}
	if got := clientCalls(t, log); !slices.Equal(got, want) {
		t.Fatalf("calls\n%q\nwant\n%q", got, want)
	}
	// Enter with no saved choice keeps observation off, and no state starts.
	if _, e := os.Stat(stateDir); !os.IsNotExist(e) {
		t.Fatal("install created state", e)
	}
	b, e := os.ReadFile(cfg)
	must(t, e)
	st, e := os.Stat(cfg)
	must(t, e)
	if st.Mode().Perm() != 0640 || string(b) != settings {
		t.Fatal(string(b), st.Mode())
	}
	must(t, os.Remove(filepath.Join(bin, "codex")))
	out, e = run("on\n", folders, binary, "install")
	if e != nil || !strings.Contains(out, "codex was not found") || !strings.Contains(out, "Local model unavailable") || !strings.Contains(out, "Started the watch service") {
		t.Fatal(e, out)
	}
	socket := serviceSocket(filepath.Join(stateDir, "watch", "store"))
	stop := func() {
		must(t, stopService(socket))
		must(t, os.RemoveAll(filepath.Dir(socket)))
	}
	t.Cleanup(stop)
	standIns(t, bin)
	clientCalls(t, log)
	choice := filepath.Join(stateDir, watch.ChoiceFile)
	before, e := os.ReadFile(choice)
	must(t, e)
	if scope, e := watch.LoadScope(stateDir); e != nil || !scope.On {
		t.Fatal(string(before), e)
	}
	// Retry from a clean shell. A default state with another choice must not take over, and Enter keeps on.
	write(t, filepath.Join(home, ".local/state/recue", watch.ChoiceFile), `{"on":false}`)
	out, e = run("", nil, binary, "install")
	if e != nil || !strings.Contains(out, prompt("on")) || !strings.Contains(out, "Started the watch service") {
		t.Fatal(out, e)
	}
	if got := clientCalls(t, log); !slices.Equal(got, want) {
		t.Fatalf("calls from a clean shell\n%q\nwant\n%q", got, want)
	}
	if after, _ := os.ReadFile(choice); !bytes.Equal(before, after) {
		t.Fatal("lost the choice")
	}
	// AT2: an answer that is neither on nor off exits nonzero and changes no choice, entry or service.
	owner := func() string {
		b, _ := os.ReadFile(filepath.Join(filepath.Dir(socket), "owner"))
		return strings.TrimSpace(string(b))
	}
	running := owner()
	out, e = run("maybe\n", nil, binary, "install")
	if e == nil || !strings.Contains(out, `unknown answer "maybe"; rerun recue install and answer on or off`) || len(clientCalls(t, log)) != 0 {
		t.Fatal(out, e)
	}
	if after, _ := os.ReadFile(choice); !bytes.Equal(before, after) {
		t.Fatal("an unknown answer changed the choice")
	}
	if pid, err := strconv.Atoi(running); err != nil || owner() != running || syscall.Kill(pid, 0) != nil {
		t.Fatalf("an unknown answer changed the service: %q then %q", running, owner())
	}
	// AT3: answering off ends the service.
	out, e = run("off\n", nil, binary, "install")
	if e != nil || !strings.Contains(out, "Observation is off") || strings.Contains(out, "Started the watch service") {
		t.Fatal(out, e)
	}
	if scope, e := watch.LoadScope(stateDir); e != nil || scope.On {
		t.Fatal("off was not saved", e)
	}
	if f, e := os.Open(filepath.Join(filepath.Dir(socket), "owner")); e == nil {
		held := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil
		f.Close()
		if held {
			t.Fatal("the service still runs after off")
		}
	}
	// AT2: a saved choice that cannot be read makes install fail and names the cause.
	write(t, choice, "{")
	out, e = run("\n", nil, binary, "install")
	if e == nil || !strings.Contains(out, choice+" is not valid; run recue install to choose on or off") {
		t.Fatal(out, e)
	}
}

// Install replaces its own entry, keeps an equal one, and leaves and reports another program's. Claude's command
// gets CLAUDE_CONFIG_DIR as the shell has it, since Claude reads another file with it, even for the same folder.
func TestInstallerEntries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, shell, saved string // CLAUDE_CONFIG_DIR in the shell, and the folder of an earlier install
		file               string // the file that Claude then reads
		want               string // the variable that its command gets
	}{
		{"unset", "", "", ".claude.json", "unset"},
		{"unset, saved default", "", ".claude", ".claude.json", "unset"},
		{"unset, saved custom", "", "conf", "conf/.claude.json", "conf"},
		{"set to the default", ".claude", "", ".claude/.claude.json", ".claude"},
		{"set to the default, saved custom", ".claude", "conf", ".claude/.claude.json", ".claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newDocFixture(t)
			log := standIns(t, f.bin)
			in := func(p string) string { return filepath.Join(f.home, p) }
			var extra []string
			if tc.shell != "" {
				extra = append(extra, "CLAUDE_CONFIG_DIR="+in(tc.shell))
			}
			if tc.saved != "" {
				must(t, privateJSON(in(".local/share/recue/install.json"), map[string]string{"CLAUDE_CONFIG_DIR": in(tc.saved)}))
			}
			if tc.want != "unset" {
				tc.want = in(tc.want)
			}
			entry := func(command string, args ...string) map[string]any {
				home := in(".claude")
				if tc.want != "unset" {
					home = tc.want
				}
				return map[string]any{"type": "stdio", "command": command, "args": args, "env": map[string]string{
					"RECUE_STATE": in(".local/state/recue"), "CLAUDE_CONFIG_DIR": home, "CODEX_HOME": in(".codex")}}
			}
			save := func(e map[string]any) {
				must(t, privateJSON(in(tc.file), map[string]any{"mcpServers": map[string]any{"recue": e}}))
				must(t, privateJSON(filepath.Join(f.bin, "codex-servers"), []any{map[string]any{"name": "recue", "transport": e}}))
			}
			// Each call starts with the client and its command, and ends with its configuration folder.
			var calls []string
			check := func(step string, success bool, want ...string) string {
				t.Helper()
				out := f.run(t, "install", "\n", success, extra...)
				var got []string
				calls = clientCalls(t, log)
				for _, call := range calls {
					parts := strings.Split(call, "|")
					got = append(got, strings.Join([]string{parts[0], parts[2], parts[len(parts)-1]}, " "))
				}
				if !slices.Equal(got, want) {
					t.Fatalf("%s: calls %q, want %q\n%s", step, got, want, out)
				}
				return out
			}
			codex := "codex add " + in(".codex")
			check("fresh", true, "claude add "+tc.want, codex)
			if tc.shell == "" {
				check("again", true, "claude add "+tc.want, codex)
			}
			save(entry("/old/bin/recue", "mcp"))
			check("older entry", true, "claude remove "+tc.want, "claude add "+tc.want, codex)
			write(t, filepath.Join(f.bin, "fail-claude"), "once\n")
			check("older entry put back", false, "claude remove "+tc.want, "claude add "+tc.want, "claude add "+tc.want, codex)
			if back := strings.Replace(calls[1], "|"+f.recue+"|", "|/old/bin/recue|", 1); back == calls[1] || calls[2] != back {
				t.Fatalf("put back %q, want %q", calls[2], back)
			}
			fail := filepath.Join(f.bin, "fail-claude")
			write(t, fail, "")
			hasStrings(t, check("older entry lost", false, "claude remove "+tc.want, "claude add "+tc.want, "claude add "+tc.want, codex), "the older entry is gone too", "rerun recue install")
			must(t, os.Remove(fail))
			save(entry(f.recue, "mcp"))
			check("same entry", true)
			foreign := entry("/other/recue", "mcp")
			delete(foreign["env"].(map[string]string), "RECUE_STATE")
			for _, e := range []map[string]any{entry("/other/tool", "serve"), foreign} {
				save(e)
				hasStrings(t, check("another program", false), "claude: another MCP server is named recue", "codex: another MCP server is named recue")
			}
		})
	}
}

// When a client's entry cannot be added, the other client is still done. Install changes neither client's hooks.
func TestInstallerGoesOnWithoutOneEntry(t *testing.T) {
	t.Parallel()
	f := newDocFixture(t)
	standIns(t, f.bin)
	hooks := map[string]string{}
	for client, file := range map[string]string{"claude": ".claude/settings.json", "codex": ".codex/hooks.json"} {
		hooks[file] = fmt.Sprintf(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"recue hook %s"}]}]}}`, client)
		write(t, filepath.Join(f.home, file), hooks[file])
	}
	write(t, filepath.Join(f.bin, "fail-codex"), "")
	out := f.run(t, "install", "\n", false)
	hasStrings(t, out, "codex: codex mcp add failed", "no luck", "claude runs recue with each new session")
	for file, want := range hooks {
		b, err := os.ReadFile(filepath.Join(f.home, file))
		must(t, err)
		if string(b) != want {
			t.Fatal(file, string(b))
		}
	}
}

// Install replaces a service that is running, and the new one follows a session that was already open.
func TestInstallerRestartsService(t *testing.T) {
	t.Parallel()
	l := newLive(t)
	bin := filepath.Join(l.base, "install bin")
	must(t, os.MkdirAll(bin, 0700))
	standIns(t, bin)
	exe, err := os.Executable()
	must(t, err)
	recue := filepath.Join(bin, "recue")
	must(t, os.Symlink(exe, recue))
	command := func(arg string) *exec.Cmd {
		cmd := exec.Command(recue, arg)
		cmd.Dir = l.root
		cmd.Env = append(append(append([]string{}, l.env...), l.extra...), "HOME="+l.base, "PATH="+bin+":/usr/bin:/bin:/usr/sbin", "RECUE_RESCAN=300ms", "RECUE_TEST_ROLE=recue")
		return cmd
	}
	old := command("watch-service")
	must(t, old.Start())
	ended := make(chan struct{})
	go func() { _ = old.Wait(); close(ended) }()
	until(t, func() bool { _, e := os.Stat(l.socket); return e == nil })
	out, err := command("install").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Started the watch service") {
		t.Fatalf("%v: %s", err, out)
	}
	select {
	case <-ended:
	default:
		t.Fatal("the older service still runs")
	}
	if pid := l.owner(); pid < 2 || pid == old.Process.Pid || !l.serving() {
		t.Fatalf("install was done before the new service answered: owner %d", pid)
	}
	l.send("a", "1", "UserPromptSubmit", "")
	until(t, func() bool { d, _ := l.disk.Read(); return d.Clients["a"].Turn == "1" })
	// A second install replaces the service again. The older one is gone when install ends.
	first := l.owner()
	again := command("install")
	again.Stdin = strings.NewReader("\n")
	out, err = again.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Started the watch service") || syscall.Kill(first, 0) == nil {
		t.Fatalf("process %d: %v: %s", first, err, out)
	}
	must(t, stopService(l.socket))
	// A store that the new service cannot load is a failed install.
	current := filepath.Join(l.disk.Dir, "current")
	write(t, current, "broken")
	out, err = command("install").CombinedOutput()
	if err == nil || strings.Contains(string(out), "Started the watch service") || !strings.Contains(string(out), "it ended at once") {
		t.Fatalf("%v: %s", err, out)
	}
}

// AT2: install asks on or off. Enter keeps the saved choice, an unknown answer changes nothing, and a saved choice
// that cannot be read is an error.
func TestInstallerChoice(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "state")
	ask := func(answer string) (string, bool, error) {
		var out strings.Builder
		on, err := installChoice(bufio.NewReader(strings.NewReader(answer)), &out, dir)
		return out.String(), on, err
	}
	out, on, err := ask("\n")
	if err != nil || on || !strings.HasSuffix(out, "[Enter keeps off] ") {
		t.Fatal(out, on, err)
	}
	if _, err = os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("Enter with no choice made the state folder", err)
	}
	for _, answer := range []string{"on", "off"} {
		if _, on, err = ask(answer + "\n"); err != nil || on != (answer == "on") {
			t.Fatal(answer, on, err)
		}
	}
	if _, on, err = ask("on\n"); err != nil || !on {
		t.Fatal(on, err)
	}
	choice := filepath.Join(dir, watch.ChoiceFile)
	saved, err := os.ReadFile(choice)
	must(t, err)
	if out, on, err = ask("\n"); err != nil || !on || !strings.HasSuffix(out, "[Enter keeps on] ") {
		t.Fatal(out, on, err)
	}
	if _, _, err = ask("yes\n"); err == nil || !strings.Contains(err.Error(), `unknown answer "yes"`) {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(choice); !bytes.Equal(b, saved) {
		t.Fatal("an unknown answer changed the choice")
	}
	for _, bad := range []string{"{", `{"on":true,"sources":["a"]}`, `{}`} {
		write(t, choice, bad)
		if _, on, err = ask("\n"); err == nil || on || !strings.Contains(err.Error(), "run recue install to choose on or off") {
			t.Fatal(bad, on, err)
		}
	}
	// An answer replaces a saved choice that cannot be read.
	if _, on, err = ask("on\n"); err != nil || !on {
		t.Fatal(on, err)
	}
	if scope, err := watch.LoadScope(dir); err != nil || !scope.On {
		t.Fatal(scope, err)
	}
}
