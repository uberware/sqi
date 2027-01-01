// SPDX-License-Identifier: AGPL-3.0-or-later

package session

import (
	"maps"
	"runtime"
	"strings"

	"github.com/uberware/sqi/internal/worker/openjd"
)

// foldEnvNames reports whether this host treats environment variable names that
// differ only in case as the same variable.
const foldEnvNames = runtime.GOOS == "windows"

// envLayer is what one environment changes: a name is in set or in unset, never
// both. A foldCase argument makes names that differ only in case the same name,
// as they are on Windows.
type envLayer struct {
	set   map[string]string
	unset map[string]bool
}

// newEnvLayer returns a layer that sets variables, which it copies.
func newEnvLayer(variables map[string]string) *envLayer {
	l := &envLayer{set: make(map[string]string, len(variables)), unset: make(map[string]bool)}
	maps.Copy(l.set, variables)
	return l
}

// apply records a directive in the layer. It replaces what the layer held for
// the same name.
func (l *envLayer) apply(op openjd.EnvOp, foldCase bool) {
	unsetEnv(l.set, op.Name, foldCase)
	maps.DeleteFunc(l.unset, func(name string, _ bool) bool { return sameEnvName(name, op.Name, foldCase) })
	switch op.Kind {
	case openjd.EnvOpSet:
		l.set[op.Name] = op.Value
	case openjd.EnvOpUnset:
		l.unset[op.Name] = true
	}
}

// onto applies the layer to env in place.
func (l *envLayer) onto(env map[string]string, foldCase bool) {
	for name := range l.unset {
		unsetEnv(env, name, foldCase)
	}
	overlayEnv(env, l.set, foldCase)
}

// overlayEnv sets over's variables in env. With foldCase, a name in env that
// differs only in case is replaced, so the process is not given both.
func overlayEnv(env, over map[string]string, foldCase bool) {
	for name, value := range over {
		unsetEnv(env, name, foldCase)
		env[name] = value
	}
}

// unsetEnv removes name from env.
func unsetEnv(env map[string]string, name string, foldCase bool) {
	if !foldCase {
		delete(env, name)
		return
	}
	maps.DeleteFunc(env, func(have, _ string) bool { return sameEnvName(have, name, foldCase) })
}

// lookupEnv returns the value of name in env, and whether env has it.
func lookupEnv(env map[string]string, name string, foldCase bool) (string, bool) {
	if value, ok := env[name]; ok || !foldCase {
		return value, ok
	}
	for have, value := range env {
		if sameEnvName(have, name, foldCase) {
			return value, true
		}
	}
	return "", false
}

func sameEnvName(a, b string, foldCase bool) bool {
	return a == b || foldCase && strings.EqualFold(a, b)
}

// pushLayer adds the layer of an environment about to be entered, holding its
// resolved variables. Directives its onEnter prints are applied to the returned
// layer.
func (s *Session) pushLayer(variables map[string]string) *envLayer {
	layer := newEnvLayer(variables)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.layers = append(s.layers, layer)
	return layer
}

// popLayer removes the innermost layer, which undoes everything its environment
// changed. Values it registered for redaction stay registered.
func (s *Session) popLayer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.layers = s.layers[:len(s.layers)-1]
}

// applyEnvOp applies an environment directive to layer. With a nil layer, as
// for an onExit action, whose environment is about to be undone, it only
// registers a redacted value. Safe for concurrent use.
func (s *Session) applyEnvOp(layer *envLayer, op openjd.EnvOp) {
	// Registered before the value is visible to any action.
	s.redact(op)
	if layer == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	layer.apply(op, foldEnvNames)
}

// ActionEnv returns the environment of an action started now: the session's
// filtered base ([Session.BaseEnv]), then the changes of every environment
// entered and not yet exited, outermost first, then extra. An environment's
// changes are its variables and the directives its onEnter printed. The base
// was filtered at session creation, and nothing layered on it is filtered. The
// returned map is the caller's. Safe for concurrent use.
func (s *Session) ActionEnv(extra map[string]string) map[string]string {
	env := make(map[string]string, len(s.baseEnv)+len(extra))
	maps.Copy(env, s.baseEnv)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, layer := range s.layers {
		layer.onto(env, foldEnvNames)
	}
	overlayEnv(env, extra, foldEnvNames)
	return env
}
