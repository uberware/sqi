// SPDX-License-Identifier: AGPL-3.0-or-later

package openjd

import (
	"strconv"
	"strings"
)

// simpleActionInterpreter is one FEATURE_BUNDLE_1 SimpleAction key (Template
// Schemas §8): the command it runs, the arguments that go before the script's
// file, and the file's extension.
type simpleActionInterpreter struct {
	key, command, ext string
	prefix            []string
}

// simpleActionInterpreters are §8's five keys, in the order its schema lists
// them. Each command is all lowercase and is expected on the worker's PATH.
var simpleActionInterpreters = []simpleActionInterpreter{
	{key: "python", command: "python", ext: ".py"},
	{key: "bash", command: "bash", ext: ".sh"},
	{key: "cmd", command: "cmd", ext: ".bat", prefix: []string{"/C"}},
	{key: "powershell", command: "powershell", ext: ".ps1", prefix: []string{"-File"}},
	{key: "node", command: "node", ext: ".js"},
}

// SimpleActionFileName is the name of the embedded file a SimpleAction
// expands into: the script is written to it, and Task.File.SimpleAction is its
// path. §8 leaves the name to the implementation.
const SimpleActionFileName = "SimpleAction"

// decodeSimpleActions records the SimpleAction keys a step carries and decodes
// the first. When the step has no script key, the SimpleAction is expanded
// into s.Script as §8 describes it, so validation, the scheduler and the worker
// all see an ordinary script. Without the extension the template is invalid
// (validateSimpleActions), but the expansion lets the rest of the step be
// checked. With a script key as well, the template is invalid and the step
// keeps its script.
func decodeSimpleActions(raw map[string]any, s *StepTemplate) error {
	var first simpleActionInterpreter
	for _, in := range simpleActionInterpreters {
		if _, ok := raw[in.key]; ok {
			if s.SimpleActionKeys == nil {
				first = in
			}
			s.SimpleActionKeys = append(s.SimpleActionKeys, in.key)
		}
	}
	if len(s.SimpleActionKeys) == 0 {
		return nil
	}
	key := first.key
	m, err := toMap(raw[key], "steps."+key)
	if err != nil {
		return err
	}
	sa := &SimpleAction{Interpreter: key, in: first}
	if sa.Script, _, err = scalarFieldStrict(m, "script", key+".script", wantString); err != nil {
		return err
	}
	if v, ok := m["let"]; ok {
		sa.LetSet = true
		if v == nil {
			v = []any{}
		}
		if sa.Let, err = strictStringSlice(v, "let", wantString); err != nil {
			return err
		}
	}
	if sa.Action, err = decodeAction(m); err != nil {
		return err
	}
	s.SimpleAction = sa
	if s.expandedSimpleAction() {
		s.Script = expandSimpleAction(sa, s.Name)
	}
	return nil
}

// expandSimpleAction returns the script §8 makes of sa: an embedded TEXT file
// holding sa's script, and an onRun action that runs the interpreter with its
// argument prefix, the file, and sa's own args. The file is runnable and its
// endOfLine is unset (AUTO), as in the reference implementation.
func expandSimpleAction(sa *SimpleAction, stepName string) *StepScript {
	in := sa.in
	args := make([]string, 0, len(in.prefix)+1+len(sa.Action.Args))
	args = append(args, in.prefix...)
	args = append(args, "{{Task.File."+SimpleActionFileName+"}}")
	args = append(args, sa.Action.Args...)
	onRun := sa.Action
	onRun.Command = in.command
	onRun.Args = args
	onRun.ArgsSet = true
	return &StepScript{
		Let:    sa.Let,
		LetSet: sa.LetSet,
		EmbeddedFiles: []EmbeddedFile{{
			Name:        SimpleActionFileName,
			Filename:    simpleActionFilename(stepName, in.ext),
			FilenameSet: true,
			Data:        sa.Script,
			Type:        EmbeddedFileTypeText,
			Runnable:    true,
		}},
		EmbeddedFilesSet: true,
		Actions:          StepActions{OnRun: onRun},
	}
}

// simpleActionFilename is the generated file's name: the step's name with
// every character outside [A-Za-z0-9_-] replaced by "_", cut so that with ext
// it fits the base filename limit (64), then ext. The base limit is used in
// place of FEATURE_BUNDLE_1's 256 to keep the name within a filesystem's
// 255-byte name limit and the file's path short on Windows. The extension is what Windows' cmd and powershell
// need; the name only makes the file recognizable in a task's log.
func simpleActionFilename(stepName, ext string) string {
	var b strings.Builder
	limit := maxEmbeddedFilenameLen - len(ext)
	for _, r := range stepName {
		if b.Len() == limit {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		b.WriteString("script")
	}
	return b.String() + ext
}

// simpleActionPointer rewrites ptr, a JSON pointer into the script a
// SimpleAction was expanded into, to the place in the SimpleAction the user
// wrote: its let, timeout and cancelation keep their paths, the file's data is
// its script, the action's args after the prefix and the script path are its
// args, and anything else the expansion generated points at the SimpleAction
// itself. Any other pointer is returned unchanged.
func (t *JobTemplate) simpleActionPointer(ptr string) string {
	rest, ok := strings.CutPrefix(ptr, "/steps/")
	if !ok {
		return ptr
	}
	idxText, rest, _ := strings.Cut(rest, "/")
	i, err := strconv.Atoi(idxText)
	if err != nil || i < 0 || i >= len(t.Steps) {
		return ptr
	}
	s := &t.Steps[i]
	if !s.expandedSimpleAction() {
		return ptr
	}
	script, ok := strings.CutPrefix(rest, "script")
	if !ok || (script != "" && script[0] != '/') {
		return ptr
	}
	base := "/steps/" + idxText + "/" + s.SimpleAction.Interpreter
	switch {
	case strings.HasPrefix(script, "/let"):
		return base + script
	case strings.HasPrefix(script, "/embeddedFiles/0/data"):
		return base + "/script"
	}
	onRun, ok := strings.CutPrefix(script, "/actions/onRun")
	if !ok {
		return base
	}
	switch {
	case strings.HasPrefix(onRun, "/timeout"), strings.HasPrefix(onRun, "/cancelation"):
		return base + onRun
	}
	return simpleActionArgPointer(base, onRun, len(s.SimpleAction.in.prefix))
}

// simpleActionArgPointer maps onRun, the rest of a pointer below the
// expanded action, to base's args when it names one of the user's args, and
// to base itself otherwise: the interpreter's prefix (prefixLen arguments) and
// the script path are the expansion's own.
func simpleActionArgPointer(base, onRun string, prefixLen int) string {
	argText, ok := strings.CutPrefix(onRun, "/args/")
	if !ok {
		return base
	}
	argText, tail, _ := strings.Cut(argText, "/")
	n, err := strconv.Atoi(argText)
	if user := n - prefixLen - 1; err == nil && user >= 0 {
		if tail != "" {
			tail = "/" + tail
		}
		return base + "/args/" + strconv.Itoa(user) + tail
	}
	return base
}

// expandedSimpleAction reports whether s's script is the expansion of its
// SimpleAction rather than a script the template gives.
func (s *StepTemplate) expandedSimpleAction() bool {
	return s.SimpleAction != nil && !s.scriptSet
}

// remapSimpleActionPointers rewrites each error's pointer with
// [JobTemplate.simpleActionPointer], so no error names the generated script.
func (t *JobTemplate) remapSimpleActionPointers(errs ValidationErrors) ValidationErrors {
	for i := range errs {
		errs[i].Pointer = t.simpleActionPointer(errs[i].Pointer)
	}
	return errs
}
