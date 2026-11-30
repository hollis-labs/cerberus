package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/hollis-labs/substrate/boot"
)

// `make runbook-check` (slice 12): the cutover runbook's commands exist in the CLI they run in.
// Every command in a fenced sh block of docs/substrate-port/cutover-runbook.md that starts at $NEW
// must resolve to a runnable command of this build's full cobra tree (the offline identity commands
// included) with each of its flags, and never to a pending stub; every command that starts at
// $LEGACY to a path of main's tree (testdata/clitree/main.tree, the 7b parity fixture) with each
// flag on that path or an ancestor. In the D2 to D9 and E steps the old CLI is limited to the
// verbs the plan lists (runbook item 7), and every legacy mutation carries --ack. A live sqlite3
// read opens the database read-only, after a test -f in its block (runbook item 17).

const runbookPath = "../../docs/substrate-port/cutover-runbook.md"

// rbCommand is one command found in the runbook.
type rbCommand struct {
	line    int
	section string   // the h3 heading it is under
	prog    string   // "$NEW", "$LEGACY", "sqlite3", "cerberus"
	words   []string // the words after prog
	text    string   // the whole line
}

// rbBlock is one fenced block's command lines, with its language.
type rbBlock struct {
	lang  string
	start int
	lines []string
}

func readRunbook(t *testing.T) (blocks []rbBlock, sections map[int]string) {
	t.Helper()
	f, err := os.Open(runbookPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	sections = map[int]string{}
	section := ""
	var cur *rbBlock
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		if cur != nil {
			if strings.HasPrefix(trimmed, "```") {
				blocks = append(blocks, *cur)
				cur = nil
				continue
			}
			cur.lines = append(cur.lines, line)
			sections[n] = section
			continue
		}
		if strings.HasPrefix(trimmed, "```") {
			cur = &rbBlock{lang: strings.TrimPrefix(trimmed, "```"), start: n + 1}
			continue
		}
		if strings.HasPrefix(line, "### ") {
			section = strings.TrimPrefix(line, "### ")
		}
	}
	if err = sc.Err(); err != nil {
		t.Fatal(err)
	}
	if cur != nil {
		t.Fatalf("runbook: a fenced block opened at line %d never closes", cur.start-1)
	}
	return blocks, sections
}

// shellSegments splits a command line into its simple commands (at unquoted |, ;, &&, || and a
// trailing &), each as words with the quotes removed. A redirection ends a segment's words. A
// comment (an unquoted # after whitespace) ends the line.
func shellSegments(line string) [][]string {
	var segs [][]string
	var words []string
	var word strings.Builder
	inWord, redirected := false, false
	var quote rune
	flushWord := func() {
		if inWord {
			w := word.String()
			if w == ">" || w == ">>" || w == "<" || w == "&>" || strings.HasPrefix(w, ">") || strings.HasPrefix(w, "2>") {
				redirected = true
			}
			if !redirected {
				words = append(words, w)
			}
		}
		word.Reset()
		inWord = false
	}
	flushSeg := func() {
		flushWord()
		if len(words) > 0 {
			segs = append(segs, words)
		}
		words, redirected = nil, false
	}
	rs := []rune(line)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == '#' && !inWord:
			flushSeg()
			return segs
		case r == ' ' || r == '\t':
			flushWord()
		case r == '|' || r == ';':
			flushSeg()
			if i+1 < len(rs) && rs[i+1] == r {
				i++
			}
		case r == '&' && i+1 < len(rs) && rs[i+1] == '&':
			flushSeg()
			i++
		case r == '&' && (i+1 == len(rs) || rs[i+1] == ' ') && !inWord:
			flushSeg()
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	flushSeg()
	return segs
}

// runbookCommands finds every $NEW, $LEGACY, sqlite3 and bare cerberus command in the sh blocks,
// and every sqlite3 command in any block.
func runbookCommands(t *testing.T) ([]rbCommand, []rbBlock, map[int]string) {
	t.Helper()
	blocks, sections := readRunbook(t)
	var out []rbCommand
	for _, b := range blocks {
		for i, line := range b.lines {
			n := b.start + i
			if strings.HasSuffix(strings.TrimSpace(line), `\`) && b.lang == "sh" {
				t.Errorf("runbook line %d continues onto the next line; keep each command on one line", n)
			}
			for _, seg := range shellSegments(line) {
				for j, w := range seg {
					if j > 0 && !commandPrefix(seg[j-1]) {
						break
					}
					switch {
					case b.lang == "sh" && (w == "$NEW" || w == "$LEGACY"):
						out = append(out, rbCommand{line: n, section: sections[n], prog: w, words: seg[j+1:], text: line})
					case w == "sqlite3":
						out = append(out, rbCommand{line: n, section: sections[n], prog: w, words: seg[j+1:], text: line})
					case b.lang == "sh" && j == 0 && w == "cerberus":
						out = append(out, rbCommand{line: n, section: sections[n], prog: w, words: seg[j+1:], text: line})
					default:
						continue
					}
					break
				}
			}
		}
	}
	return out, blocks, sections
}

// envAssign is a shell variable assignment before a command.
var envAssign = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// commandPrefix reports whether a word can come before a command in the same simple command: an
// assignment, a keyword, or a wrapper that runs the rest of the line ($NEW as ln's argument is not
// a command).
func commandPrefix(w string) bool {
	switch w {
	case "do", "then", "else", "until", "while", "if", "!", "time", "env", "--", "dbus-run-session":
		return true
	}
	return envAssign.MatchString(w)
}

// fullTree is this build's whole command tree, as `cerberus identity …` builds it: every module,
// with the boot hooks, over a scratch data directory (the offline identity commands exist only
// when the identity module starts). Nothing is served.
func fullTree(t *testing.T) *cobra.Command {
	t.Helper()
	base := t.TempDir()
	override := filepath.Join(base, "override.yaml")
	if err := os.WriteFile(override, []byte("httphost: { addr: \"127.0.0.1:0\" }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CERBERUS_DATA_DIR", filepath.Join(base, "data"))
	t.Setenv("SUBSTRATE_CONFIG", override)
	ctx := context.Background()
	started, err := boot.StartWith(ctx, substrateApp, substrateModules, substrateConfigJSON, bootOptions(os.Getenv))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = started.Stop(ctx) })
	return rootCommand(ctx, &cerberus{app: started.App, home: os.Getenv("HOME")})
}

// resolveNew walks words down the cobra tree: each word that names a subcommand descends, and the
// first flag or argument stops the walk. It returns the command and the problems found.
func resolveNew(root *cobra.Command, words []string) (*cobra.Command, []string) {
	cmd := root
	var args []string
	var problems []string
	i := 0
	for ; i < len(words); i++ {
		w := words[i]
		if strings.HasPrefix(w, "-") {
			break
		}
		next := childNamed(cmd, w)
		if next == nil {
			break
		}
		cmd = next
	}
	for ; i < len(words); i++ {
		w := words[i]
		if !strings.HasPrefix(w, "-") || w == "-" || w == "--" {
			args = append(args, w)
			continue
		}
		if f := lookupFlag(cmd, w); f != "" {
			problems = append(problems, f)
		}
	}
	if !cmd.Runnable() {
		problems = append(problems, fmt.Sprintf("%q is a group, not a command (unknown subcommand %v)", cmd.CommandPath(), args))
	}
	if strings.Contains(cmd.Long, "\nPending (") {
		problems = append(problems, fmt.Sprintf("%q is pending in this build: %s", cmd.CommandPath(), strings.TrimSpace(cmd.Long)))
	}
	return cmd, problems
}

// lookupFlag returns a problem when flag w (--name, --name=value or -x) is not defined on cmd.
func lookupFlag(cmd *cobra.Command, w string) string {
	if w == "--help" || w == "-h" {
		return ""
	}
	if strings.HasPrefix(w, "--") {
		name, _, _ := strings.Cut(strings.TrimPrefix(w, "--"), "=")
		if cmd.Flags().Lookup(name) != nil || cmd.InheritedFlags().Lookup(name) != nil || cmd.PersistentFlags().Lookup(name) != nil {
			return ""
		}
		return fmt.Sprintf("%q has no flag --%s", cmd.CommandPath(), name)
	}
	short := strings.TrimPrefix(w, "-")
	if len(short) != 1 {
		return fmt.Sprintf("%q: %q is not a flag", cmd.CommandPath(), w)
	}
	if cmd.Flags().ShorthandLookup(short) != nil || cmd.InheritedFlags().ShorthandLookup(short) != nil {
		return ""
	}
	return fmt.Sprintf("%q has no flag -%s", cmd.CommandPath(), short)
}

// legacyTree is main.tree as path -> its long and short flag names.
type legacyTree map[string]map[string]bool

func readLegacyTree(t *testing.T) legacyTree {
	t.Helper()
	tree := legacyTree{}
	for _, c := range readOldTree(t) {
		flags := map[string]bool{"--help": true, "-h": true}
		for _, f := range c.flags {
			long, short, ok := strings.Cut(f, "/")
			flags[long] = true
			if ok {
				flags[short] = true
			}
		}
		tree[c.path] = flags
	}
	return tree
}

// resolveLegacy walks words down main's tree as resolveNew does, and checks each flag on the path
// or an ancestor (main.tree lists a command's own flags; a group's persistent flags show on the group).
func resolveLegacy(tree legacyTree, words []string) (string, []string) {
	path := "cerberus"
	i := 0
	for ; i < len(words); i++ {
		w := words[i]
		if strings.HasPrefix(w, "-") {
			break
		}
		if _, ok := tree[path+" "+w]; !ok {
			break
		}
		path += " " + w
	}
	var problems []string
	var args []string
	for ; i < len(words); i++ {
		w := words[i]
		if !strings.HasPrefix(w, "-") {
			args = append(args, w)
			continue
		}
		name, _, _ := strings.Cut(w, "=")
		found := false
		for p := path; ; p = p[:strings.LastIndex(p, " ")] {
			if tree[p][name] {
				found = true
				break
			}
			if !strings.Contains(p, " ") {
				break
			}
		}
		if !found {
			problems = append(problems, fmt.Sprintf("%q has no flag %s in main.tree", path, name))
		}
	}
	if path == "cerberus" {
		problems = append(problems, fmt.Sprintf("no command %v in main.tree", args))
	} else if hasChildren(tree, path) && len(args) > 0 && !strings.HasPrefix(args[0], "<") {
		problems = append(problems, fmt.Sprintf("%q has no subcommand %q in main.tree", path, args[0]))
	}
	return path, problems
}

func hasChildren(tree legacyTree, path string) bool {
	for p := range tree {
		if strings.HasPrefix(p, path+" ") {
			return true
		}
	}
	return false
}

// legacyAllowed is runbook item 7: the old verbs allowed from D2 to D9 (and while old stays in
// standby, through E): plan 7.1's standby path.
var legacyAllowed = map[string]bool{
	"cerberus resource status": true, "cerberus resource apply": true, "cerberus resource stop": true,
	"cerberus resource reload": true, "cerberus daemon status": true, "cerberus audit verify": true,
	"cerberus host list": true, "cerberus host history": true,
}

// legacyNeedsAck are the old mutations that standby refuses without --ack, and that the runbook
// always runs with it.
var legacyNeedsAck = map[string]bool{
	"cerberus resource stop": true, "cerberus resource apply": true, "cerberus resource reload": true,
	"cerberus resource deploy": true, "cerberus resource sync": true, "cerberus resource remove": true,
}

// standbySection reports whether a runbook section is one of the D2 to D9 or E steps.
var standbySection = regexp.MustCompile(`^(D[2-9]|E[0-9]*)[a-z]?\.`)

func TestCutoverRunbookCommandsExist(t *testing.T) {
	cmds, blocks, _ := runbookCommands(t)
	root := fullTree(t)
	legacy := readLegacyTree(t)
	var nNew, nLegacy int
	for _, c := range cmds {
		where := fmt.Sprintf("runbook line %d (%s): %s", c.line, c.section, strings.TrimSpace(c.text))
		if (c.prog == "$NEW" || c.prog == "$LEGACY") && len(c.words) >= 2 && c.words[0] == "register" && !placeholderChecked(blocks, c.line, c.words[1]) {
			t.Errorf("%s: no `! grep -q '<OLD_DAEMON_PATH>' %s` precedes this register in its block (runbook O8)", where, c.words[1])
		}
		// Old's register does not check a PATH entry; new's validate refuses one that is not
		// absolute (an unfilled placeholder), so it precedes every register in its block.
		if (c.prog == "$NEW" || c.prog == "$LEGACY") && len(c.words) >= 2 && c.words[0] == "register" && !newValidated(blocks, c.line, c.words[1]) {
			t.Errorf("%s: no `$NEW validate %s` precedes this register in its block", where, c.words[1])
		}
		switch c.prog {
		case "cerberus":
			t.Errorf("%s: a bare `cerberus` runs whichever build is on PATH; write $NEW or $LEGACY", where)
		case "$NEW":
			nNew++
			cmd, problems := resolveNew(root, c.words)
			for _, p := range problems {
				t.Errorf("%s: %s", where, p)
			}
			t.Logf("$NEW    %-40s line %d", cmd.CommandPath(), c.line)
		case "$LEGACY":
			nLegacy++
			path, problems := resolveLegacy(legacy, c.words)
			for _, p := range problems {
				t.Errorf("%s: %s", where, p)
			}
			if standbySection.MatchString(c.section) && !legacyAllowed[path] {
				t.Errorf("%s: %q is not one of the old verbs allowed from D2 to D9 (runbook item 7)", where, path)
			}
			if legacyNeedsAck[path] && !contains(c.words, "--ack") {
				t.Errorf("%s: every legacy stop and apply uses --ack (runbook item 7)", where)
			}
			if standbySection.MatchString(c.section) && strings.HasPrefix(path, "cerberus resource ") && !contains(c.words, "cerberus-substrate") {
				t.Errorf("%s: in standby the old CLI operates only cerberus-substrate", where)
			}
			t.Logf("$LEGACY %-40s line %d", path, c.line)
		}
	}
	if nNew < 20 || nLegacy < 10 {
		t.Fatalf("found %d $NEW and %d $LEGACY commands: is the runbook's sh block format intact?", nNew, nLegacy)
	}
	t.Logf("checked %d $NEW and %d $LEGACY commands", nNew, nLegacy)
}

// copyRead matches a sqlite3 database argument that is a copy in the snapshot or scratch
// directory, never a live database.
var copyRead = regexp.MustCompile(`^(\$SNAP|<snapshot-dir>|<scratch-dir>)/`)

func TestCutoverRunbookSQLiteReadsAreReadOnly(t *testing.T) {
	cmds, blocks, _ := runbookCommands(t)
	n := 0
	for _, c := range cmds {
		if c.prog != "sqlite3" {
			continue
		}
		n++
		where := fmt.Sprintf("runbook line %d (%s): %s", c.line, c.section, strings.TrimSpace(c.text))
		db := ""
		for _, w := range c.words {
			if !strings.HasPrefix(w, "-") {
				db = w
				break
			}
		}
		if copyRead.MatchString(db) {
			continue
		}
		if !strings.HasPrefix(db, "file:") || !strings.HasSuffix(db, "?mode=ro") {
			t.Errorf("%s: a live sqlite3 read opens %q; open it only as \"file:<absolute path>?mode=ro\" (runbook item 17)", where, db)
			continue
		}
		path := strings.TrimSuffix(strings.TrimPrefix(db, "file:"), "?mode=ro")
		if !testedBefore(blocks, c.line, path) {
			t.Errorf("%s: no `test -f %s` precedes this read in its block (runbook item 17)", where, path)
		}
	}
	if n == 0 {
		t.Fatal("the runbook has no sqlite3 line: the check found nothing to check")
	}
	t.Logf("checked %d sqlite3 lines", n)
}

// The check itself: a live read without mode=ro, a plain path, or one with no test -f before it
// is caught; a snapshot copy is not a live read.
func TestCutoverRunbookSQLiteCheckCatches(t *testing.T) {
	for line, live := range map[string]bool{
		`sqlite3 "$OLD_DB" "select 1"`:                     true,
		`sqlite3 'file:/x/main.db' "select 1"`:             true,
		`sqlite3 "file:$OLD_DB?mode=ro" ".backup $SNAP/m"`: false,
		`sqlite3 "$SNAP/main.db" "pragma integrity_check"`: false,
	} {
		seg := shellSegments(line)[0]
		db := seg[1]
		bad := !copyRead.MatchString(db) && (!strings.HasPrefix(db, "file:") || !strings.HasSuffix(db, "?mode=ro"))
		if bad != live {
			t.Errorf("%s: flagged %v, want %v", line, bad, live)
		}
	}
	blocks := []rbBlock{{lang: "sh", start: 10, lines: []string{`test -f "$OLD_DB"`, `sqlite3 "file:$OLD_DB?mode=ro" "select 1"`}}}
	if !testedBefore(blocks, 11, "$OLD_DB") || testedBefore(blocks, 10, "$OLD_DB") {
		t.Fatal("testedBefore")
	}
}

// The parser sees a command anywhere in a pipeline, after env assignments and wrappers, and
// ignores what is quoted, redirected or commented.
func TestCutoverRunbookParser(t *testing.T) {
	for line, want := range map[string]string{
		`$NEW resource list -o json > $RB/x.json`:                                                  "$NEW resource list -o json",
		`jq -r '.sessions[] | .id' f | while read -r id; do $NEW resource apply "$id" --ack; done`: "$NEW resource apply $id --ack",
		`HOME=/s dbus-run-session -- $NEW migrate-from --old-home /a`:                              "$NEW migrate-from --old-home /a",
		`until $LEGACY daemon status | grep -q 'standby'; do sleep 1; done`:                        "$LEGACY daemon status",
		`ln -s "$NEW" <cli-dir>/.cerberus.next`:                                                    "",
		`curl -H "Authorization: Bearer $(cat k)" $API/x # $NEW not here`:                          "",
	} {
		got := ""
		for _, seg := range shellSegments(line) {
			for j, w := range seg {
				if j > 0 && !commandPrefix(seg[j-1]) {
					break
				}
				if w == "$NEW" || w == "$LEGACY" {
					got = strings.Join(seg[j:], " ")
				}
			}
		}
		if got != want {
			t.Errorf("%s:\n  got  %q\n  want %q", line, got, want)
		}
	}
	root := &cobra.Command{Use: "cerberus"}
	grp := &cobra.Command{Use: "resource"}
	list := &cobra.Command{Use: "list", Run: func(*cobra.Command, []string) {}}
	list.Flags().StringP("output", "o", "", "")
	grp.AddCommand(list)
	root.AddCommand(grp)
	if _, p := resolveNew(root, strings.Fields("resource list -o json")); len(p) != 0 {
		t.Errorf("resource list -o json: %v", p)
	}
	if _, p := resolveNew(root, strings.Fields("resource lst")); len(p) == 0 {
		t.Error("an unknown subcommand passed")
	}
	if _, p := resolveNew(root, strings.Fields("resource list --nope")); len(p) == 0 {
		t.Error("an unknown flag passed")
	}
	legacy := legacyTree{"cerberus resource": {}, "cerberus resource stop": {"--ack": true}}
	if _, p := resolveLegacy(legacy, strings.Fields("resource stop x --ack")); len(p) != 0 {
		t.Errorf("legacy stop: %v", p)
	}
	if _, p := resolveLegacy(legacy, strings.Fields("resource start x")); len(p) == 0 {
		t.Error("a legacy verb main never had passed")
	}
}

// testedBefore reports whether a `test -f <path>` line precedes runbook line n in n's block.
func testedBefore(blocks []rbBlock, n int, path string) bool {
	for _, b := range blocks {
		if n < b.start || n >= b.start+len(b.lines) {
			continue
		}
		for _, l := range b.lines[:n-b.start] {
			for _, seg := range shellSegments(l) {
				if len(seg) >= 3 && seg[0] == "test" && seg[1] == "-f" && seg[2] == path {
					return true
				}
			}
		}
	}
	return false
}

// placeholderChecked reports whether `! grep -q '<OLD_DAEMON_PATH>' <file>` precedes runbook line n
// in n's block: the descriptor copy about to be registered carries old's daemon PATH, not the
// placeholder.
func placeholderChecked(blocks []rbBlock, n int, file string) bool {
	for _, b := range blocks {
		if n < b.start || n >= b.start+len(b.lines) {
			continue
		}
		for _, l := range b.lines[:n-b.start] {
			for _, seg := range shellSegments(l) {
				if len(seg) == 5 && seg[0] == "!" && seg[1] == "grep" && seg[2] == "-q" && seg[3] == "<OLD_DAEMON_PATH>" && seg[4] == file {
					return true
				}
			}
		}
	}
	return false
}

// newValidated reports whether `$NEW validate <file>` precedes runbook line n in n's block.
func newValidated(blocks []rbBlock, n int, file string) bool {
	for _, b := range blocks {
		if n < b.start || n >= b.start+len(b.lines) {
			continue
		}
		for _, l := range b.lines[:n-b.start] {
			for _, seg := range shellSegments(l) {
				if len(seg) == 3 && seg[0] == "$NEW" && seg[1] == "validate" && seg[2] == file {
					return true
				}
			}
		}
	}
	return false
}

func contains(words []string, w string) bool {
	for _, x := range words {
		if x == w {
			return true
		}
	}
	return false
}
