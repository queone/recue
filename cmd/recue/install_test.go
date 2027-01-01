package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/queone/recue/internal/notes"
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
	root := filepath.Join(home, "source tree")
	stateDir := filepath.Join(home, "my state")
	cache, e := exec.Command("go", "env", "GOCACHE").Output()
	must(t, e)
	gobin, e := exec.LookPath("go")
	must(t, e)
	must(t, os.MkdirAll(bin, 0700))
	must(t, os.Symlink(gobin, filepath.Join(bin, "go")))
	log := standIns(t, bin)
	must(t, os.MkdirAll(filepath.Join(root, "api"), 0700))
	must(t, exec.Command("git", "init", "-q", filepath.Join(root, "api")).Run())
	claude, codex := filepath.Join(home, "Claude conf"), filepath.Join(home, "Codex conf")
	cfg := filepath.Join(claude, "settings.json")
	oldHooks := `{"disableAllHooks":true,"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/old/bin/recue hook claude"},{"type":"command","command":"keep-me"}]}]}}`
	write(t, cfg, oldHooks)
	must(t, os.Chmod(cfg, 0640))
	if runtime.GOOS == "darwin" {
		must(t, exec.Command("/bin/chmod", "+a", "everyone allow readattr", cfg).Run())
	}
	// Dependencies come from the local module cache, which serves as a file proxy.
	modcache, e := exec.Command("go", "env", "GOMODCACHE").Output()
	must(t, e)
	proxy := candidateProxy(t, filepath.Join(base, "proxy")) + ",file://" + filepath.Join(strings.TrimSpace(string(modcache)), "cache", "download")
	env := []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin", "GOCACHE=" + strings.TrimSpace(string(cache)), "GOBIN=" + bin, "GOPROXY=" + proxy, "GOSUMDB=off", "GOFLAGS=-modcacherw", "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "RECUE_GRACE=1s"}
	folders := []string{"RECUE_ROOT=" + root, "RECUE_STATE=" + stateDir, "CLAUDE_CONFIG_DIR=" + claude, "CODEX_HOME=" + codex}
	run := func(input string, extra []string, args ...string) (string, error) {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = home
		cmd.Env = append(append([]string{}, env...), extra...)
		cmd.Stdin = strings.NewReader(input)
		b, e := cmd.CombinedOutput()
		return string(b), e
	}
	binary := filepath.Join(bin, "recue")
	out, e := run("", folders, gobin, "run", programURL+"/cmd/recue@latest", "install")
	if e != nil || !strings.Contains(out, "codex runs recue with each new session") || strings.Contains(out, "Started the watch service") {
		t.Fatalf("bootstrap: %v %s", e, out)
	}
	out, e = run("", nil, binary, "-v")
	if e != nil || strings.TrimSpace(out) != "recue v"+programVersion {
		t.Fatal(out, e)
	}
	args := func(client, flag, root, home string) string {
		vars := ""
		for _, kv := range []string{folders[2], folders[3], root, folders[1]} {
			if kv != "" {
				vars += "|" + flag + "|" + kv
			}
		}
		return client + "|mcp|add" + map[string]string{"claude": "|-s|user"}[client] + vars + "|--|recue|" + binary + "|mcp|" + home
	}
	want := []string{args("claude", "-e", folders[0], claude), args("codex", "--env", folders[0], codex)}
	if got := clientCalls(t, log); !slices.Equal(got, want) {
		t.Fatalf("calls\n%q\nwant\n%q", got, want)
	}
	// No repository access or state starts when the operator skips scope selection.
	if _, e := os.Stat(stateDir); !os.IsNotExist(e) {
		t.Fatal("install created state", e)
	}
	b, e := os.ReadFile(cfg)
	must(t, e)
	st, e := os.Stat(cfg)
	must(t, e)
	if st.Mode().Perm() != 0640 || bytes.Contains(b, []byte("recue")) || !bytes.Contains(b, []byte("keep-me")) || !bytes.Contains(b, []byte(`"disableAllHooks": true`)) {
		t.Fatal(string(b), st.Mode())
	}
	if runtime.GOOS == "darwin" {
		acl, e := exec.Command("/bin/ls", "-le", cfg).Output()
		must(t, e)
		if !bytes.Contains(acl, []byte("everyone allow readattr")) {
			t.Fatal(string(acl))
		}
	}
	must(t, os.Remove(filepath.Join(bin, "codex")))
	out, e = run("individual\n\napi\n", folders, binary, "install")
	if e != nil || !strings.Contains(out, "codex was not found") || !strings.Contains(out, "Local model unavailable") || !strings.Contains(out, "Started the watch service") {
		t.Fatal(e, out)
	}
	stop := func() {
		p, e := activePilot(setup{root: root, state: stateDir})
		must(t, e)
		must(t, stopService(p.socket))
		must(t, os.RemoveAll(filepath.Dir(p.socket)))
	}
	t.Cleanup(stop)
	standIns(t, bin)
	clientCalls(t, log)
	scope, e := watch.LoadScope(stateDir, root)
	must(t, e)
	if !scope.Allows("api") || scope.Allows(".") {
		t.Fatal(scope)
	}
	before, e := os.ReadFile(filepath.Join(stateDir, watch.ScopeFile))
	must(t, e)
	// Retry from a clean shell. A default state with a different grant must not take over.
	write(t, filepath.Join(home, ".local/state/recue", watch.ScopeFile), `{"sources":["different"]}`)
	out, e = run("", nil, binary, "install")
	if e != nil {
		t.Fatal(out, e)
	}
	if got := clientCalls(t, log); !slices.Equal(got, want) {
		t.Fatalf("calls from a clean shell\n%q\nwant\n%q", got, want)
	}
	after, e := os.ReadFile(filepath.Join(stateDir, watch.ScopeFile))
	must(t, e)
	if !bytes.Equal(before, after) {
		t.Fatal("lost selection")
	}
	stop()
	out, e = run("all\n\n", nil, binary, "install")
	if e != nil {
		t.Fatal(out, e)
	}
	clientCalls(t, log)
	// The previously installed root may now be gone. Keeping all must not need it.
	must(t, os.Rename(root, root+"-moved"))
	want = []string{args("claude", "-e", "", claude), args("codex", "--env", "", codex)}
	for range 2 {
		out, e = run("", nil, binary, "install")
		if e != nil {
			t.Fatal(out, e)
		}
		if got := clientCalls(t, log); !slices.Equal(got, want) {
			t.Fatalf("all sessions kept an obsolete root\n%q\nwant\n%q", got, want)
		}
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
				return map[string]any{"type": "stdio", "command": command, "args": args, "env": map[string]string{"RECUE_ROOT": in("code"),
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

// When a client's entry cannot be added, its hooks stay as they are. The other client is still done.
func TestInstallerKeepsHooksWithoutEntry(t *testing.T) {
	t.Parallel()
	f := newDocFixture(t)
	standIns(t, f.bin)
	hooks := map[string]string{}
	for client, file := range map[string]string{"claude": ".claude/settings.json", "codex": ".codex/hooks.json"} {
		hooks[client] = fmt.Sprintf(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"recue hook %s"}]}]}}`, client)
		write(t, filepath.Join(f.home, file), hooks[client])
	}
	write(t, filepath.Join(f.bin, "fail-codex"), "")
	out := f.run(t, "install", "\n", false)
	hasStrings(t, out, "codex: codex mcp add failed", "no luck", "claude hooks of recue removed")
	b, err := os.ReadFile(filepath.Join(f.home, ".codex/hooks.json"))
	must(t, err)
	if string(b) != hooks["codex"] {
		t.Fatal(string(b))
	}
	b, err = os.ReadFile(filepath.Join(f.home, ".claude/settings.json"))
	must(t, err)
	if strings.Contains(string(b), "recue") {
		t.Fatal(string(b))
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
	// Another root for individual folders has another lock. The older root's service is gone when install ends.
	first := l.owner()
	// A session that opens as soon as the new entry exists must find the older service gone.
	claude := filepath.Join(bin, "claude")
	script, err := os.ReadFile(claude)
	must(t, err)
	write(t, claude, strings.Replace(string(script), "#!/bin/sh\n", fmt.Sprintf("#!/bin/sh\nkill -0 %d 2>/dev/null && : >'%s/overlap'\n", first, bin), 1))
	moved := command("install")
	moved.Stdin = strings.NewReader("individual\n" + filepath.Join(l.root, "alpha") + "\n.\n")
	out, err = moved.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Started the watch service") || syscall.Kill(first, 0) == nil {
		t.Fatalf("process %d: %v: %s", first, err, out)
	}
	if _, err = os.Stat(filepath.Join(bin, "overlap")); err == nil {
		t.Fatal("the older service still ran when the new entry was added")
	}
	p, err := activePilot(setup{root: filepath.Join(l.root, "alpha"), state: l.state})
	must(t, err)
	must(t, stopService(p.socket))
	must(t, os.RemoveAll(filepath.Dir(p.socket)))
	l.scope(".", "alpha")
	// A store that the new service cannot load is a failed install.
	current := filepath.Join(l.disk.Dir, "current")
	write(t, current, "broken")
	out, err = command("install").CombinedOutput()
	if err == nil || strings.Contains(string(out), "Started the watch service") || !strings.Contains(string(out), "it ended at once") {
		t.Fatalf("%v: %s", err, out)
	}
}

//gavel:serial sets the root environment used by the interactive installer
func TestInstallerExplicitOff(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "root")
	must(t, os.Mkdir(root, 0700))
	t.Setenv("RECUE_ROOT", root)
	_, on, e := installScope(bufio.NewReader(strings.NewReader("all\n\n")), io.Discard, home, home)
	must(t, e)
	if !on {
		t.Fatal("all disabled")
	}
	_, on, e = installScope(bufio.NewReader(strings.NewReader("off\n")), io.Discard, home, home)
	must(t, e)
	if on {
		t.Fatal("off enabled")
	}
}

// Removing recue's hooks keeps every other hook, and a recue hook that someone changed, which it names.
func TestRemoveHooks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "hooks.json")
	prefix := "env RECUE_STATE='/a state' CLAUDE_CONFIG_DIR=/c CODEX_HOME=/x /old/bin/recue hook "
	group := func(matcher string, commands ...string) map[string]any {
		var items []any
		for _, c := range commands {
			items = append(items, map[string]any{"type": "command", "command": c})
		}
		g := map[string]any{"hooks": items}
		if matcher != "" {
			g["matcher"] = matcher
		}
		return g
	}
	for client, matcher := range map[string]string{"claude": "Write|Edit|MultiEdit", "codex": "apply_patch"} {
		own := prefix + client
		must(t, privateJSON(path, map[string]any{"keep": 12345678901234567, "hooks": map[string]any{"SessionStart": []any{group("", own)}, "UserPromptSubmit": []any{group("", own, "mine"), group("", "theirs")},
			"PostToolUse": []any{group(matcher, own)}, "Stop": []any{group("", own)}, "SessionEnd": []any{group("", own)}, "PreToolUse": []any{group("", "guard")}}}))
		must(t, os.Chmod(path, 0640))
		removed, err := removeHooks(path, client)
		must(t, err)
		if !removed {
			t.Fatal("nothing removed")
		}
		b, err := os.ReadFile(path)
		must(t, err)
		got, err := readSettings(b)
		must(t, err)
		clean, err := json.Marshal(got)
		must(t, err)
		if want := `{"hooks":{"PreToolUse":[{"hooks":[{"command":"guard","type":"command"}]}],"UserPromptSubmit":[{"hooks":[{"command":"mine","type":"command"}]},{"hooks":[{"command":"theirs","type":"command"}]}]},"keep":12345678901234567}`; string(clean) != want {
			t.Fatalf("%s left\n%s", client, clean)
		}
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0640 {
			t.Fatal(st.Mode(), err)
		}
		if removed, err = removeHooks(path, client); removed || err != nil {
			t.Fatal("a second removal changed something", err)
		}
	}
	// A hook that install never wrote stays, also beside one that goes.
	for _, cmd := range []string{"sh -c 'recue hook codex'", "env CMD=recue helper", "sh -c '\"/old/recue\" hook codex'",
		"env RECUE_ROOT=/r RECUE_STATE=/s RECUE_PYTHON=/v/bin/python CLAUDE_CONFIG_DIR=/c CODEX_HOME=/x /old/bin/recue hook codex"} {
		must(t, privateJSON(path, map[string]any{"hooks": map[string]any{"SessionStart": []any{group("resume", prefix+"codex")}, "Stop": []any{group("", cmd, prefix+"codex")}}}))
		removed, err := removeHooks(path, "codex")
		if !removed || err == nil || !strings.Contains(err.Error(), "custom recue hook stays under Stop") || !strings.Contains(err.Error(), "under SessionStart") {
			t.Fatal(cmd, removed, err)
		}
		b, e := os.ReadFile(path)
		must(t, e)
		if strings.Count(string(b), prefix+"codex") != 1 || !strings.Contains(string(b), "resume") || strings.Count(string(b), `"command":`) != 2 {
			t.Fatal(string(b))
		}
	}
	// So does one that someone made run after every tool.
	must(t, privateJSON(path, map[string]any{"hooks": map[string]any{"PostToolUse": []any{group("", prefix+"codex")}}}))
	if removed, err := removeHooks(path, "codex"); removed || err == nil || !strings.Contains(err.Error(), "under PostToolUse") {
		t.Fatal("a hook after every tool was not kept:", removed, err)
	}
	// So does one whose matcher install could not have written.
	must(t, privateJSON(path, map[string]any{"hooks": map[string]any{"Stop": []any{map[string]any{"matcher": 5, "hooks": group("", prefix+"codex")["hooks"]}}}}))
	if removed, err := removeHooks(path, "codex"); removed || err == nil {
		t.Fatal("a hook with a strange matcher was not kept:", removed, err)
	}
	// A file that cannot be read as settings is not changed, and a missing one is not made.
	write(t, path, "broken")
	if _, err := removeHooks(path, "codex"); err == nil {
		t.Fatal("read broken settings")
	}
	if b, _ := os.ReadFile(path); string(b) != "broken" {
		t.Fatal("changed broken settings")
	}
	if removed, err := removeHooks(filepath.Join(dir, "none", "hooks.json"), "codex"); removed || err != nil {
		t.Fatal(removed, err)
	}
}

func TestIndividualGrantsDoNotShareLiveEvidenceAcrossRoots(t *testing.T) {
	t.Parallel()
	w := newWatchWorld(t, "api")
	for _, dir := range []string{w.root, filepath.Join(w.base, "second")} {
		must(t, os.MkdirAll(filepath.Join(dir, "api"), 0700))
	}
	root, e := filepath.EvalSymlinks(w.root)
	must(t, e)
	disk := watch.LiveStore{Dir: filepath.Join(w.state, "watch", notes.RootKey(root))}
	must(t, disk.Update(func(d *watch.LiveData) error {
		d.Compass = append(d.Compass, watch.Entry{Repo: "api", Text: "first root only", Kind: watch.KindIdea})
		return nil
	}))
	first := w.okW(nil, "log")
	if !strings.Contains(first, "1 compass chunks") {
		t.Fatal(first)
	}
	second := w.okW([]string{"RECUE_ROOT=" + filepath.Join(w.base, "second")}, "log")
	if strings.Contains(second, "1 compass chunks") {
		t.Fatal("shared first root's evidence")
	}
}
