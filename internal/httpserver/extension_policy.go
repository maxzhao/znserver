package httpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var (
	errExtensionPolicy     = errors.New("applied Ability policy unavailable; initialize the owning project in a fresh Neovim")
	errExtensionProhibited = errors.New("extension prohibited by applied Ability policy")
)

// This is a read-only consumer of Maxa's startup-owned snapshot. In particular,
// requested _meta.yaml modes and Web-host restarts never establish availability.
type appliedAbilityPolicy struct {
	Version     int      `json:"version"`
	ProjectRoot string   `json:"project_root"`
	Default     string   `json:"default"`
	Disabled    []string `json:"disabled"`
	Enabled     []string `json:"enabled"`
	Generation  *struct {
		ID        string          `json:"id"`
		StartedAt json.RawMessage `json:"started_at"`
	} `json:"generation"`
}

func readAppliedAbilityPolicy(project string) (appliedAbilityPolicy, error) {
	var policy appliedAbilityPolicy
	fail := func(reason string) (appliedAbilityPolicy, error) {
		return policy, fmt.Errorf("%w: %s", errExtensionPolicy, reason)
	}
	physical, err := filepath.EvalSymlinks(project)
	if err != nil || !filepath.IsAbs(project) || filepath.Clean(project) != project || physical != project {
		return fail("owner is not a canonical project root")
	}
	for _, path := range []string{filepath.Join(project, ".maxa"), filepath.Join(project, ".maxa", "tmp")} {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			return fail("snapshot directory missing or not physical")
		}
	}
	path := filepath.Join(project, ".maxa", "tmp", "ability-policy.json")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return fail("snapshot missing or not a regular file")
	}
	root, err := os.OpenRoot(project)
	if err != nil {
		return fail("owner unreadable")
	}
	defer root.Close()
	file, err := root.Open(".maxa/tmp/ability-policy.json")
	if err != nil {
		return fail("snapshot unreadable")
	}
	defer file.Close()
	raw, err := io.ReadAll(file)
	if err != nil {
		return fail("snapshot unreadable")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&policy); err != nil {
		return fail("invalid snapshot JSON or fields")
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF || policy.Version != 2 || policy.ProjectRoot != project ||
		(policy.Default != "enabled" && policy.Default != "disabled") ||
		policy.Disabled == nil || policy.Enabled == nil || policy.Generation == nil {
		return fail("invalid snapshot version, owner, default or required fields")
	}
	generation := policy.Generation
	started, err := strconv.ParseFloat(string(generation.StartedAt), 64)
	// Lua's writer may encode microseconds in exponent notation. Require an
	// exact positive integer within its IEEE-754 safe range, not a Go int token.
	if err != nil || math.IsNaN(started) || math.IsInf(started, 0) || started <= 0 || started > 9007199254740991 || math.Trunc(started) != started || strings.TrimSpace(generation.ID) == "" {
		return fail("invalid startup generation")
	}
	validateNames := func(names []string, label string) error {
		previous := ""
		for _, name := range names {
			if !validExtensionName(name) || name <= previous {
				return fmt.Errorf("%s names must be valid, sorted and unique", label)
			}
			previous = name
		}
		return nil
	}
	if err := validateNames(policy.Disabled, "disabled"); err != nil {
		return fail(err.Error())
	}
	if err := validateNames(policy.Enabled, "enabled"); err != nil {
		return fail(err.Error())
	}
	if policy.Default == "enabled" && len(policy.Enabled) > 0 {
		return fail("enabled list must be empty when default is enabled")
	}
	if policy.Default == "disabled" && len(policy.Disabled) > 0 {
		return fail("disabled list must be empty when default is disabled")
	}
	return policy, nil
}

func (p appliedAbilityPolicy) prohibits(name string) bool {
	if p.Default == "disabled" {
		for _, enabled := range p.Enabled {
			if enabled == name {
				return false
			}
		}
		return true
	}
	for _, disabled := range p.Disabled {
		if disabled == name {
			return true
		}
	}
	return false
}

func checkExtensionPolicy(e extension) error {
	if e.policyRoot == "" { // Ownerless global singletons retain host-global behavior.
		return nil
	}
	policy, err := readAppliedAbilityPolicy(e.policyRoot)
	if err != nil {
		return err
	}
	if policy.prohibits(e.Name) {
		return errExtensionProhibited
	}
	return nil
}

// Reconcile only owned Web-service slots. Existing retirement cancels health
// waits/streams and drains accepted finite operations before stopping a process.
func (m *extensionSupervisor) reconcilePolicy(project string) (appliedAbilityPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Read under the retirement lock. An old pre-lock observation must not
	// retire a later, legitimately reactivated instance after another request.
	policy, err := readAppliedAbilityPolicy(project)
	if m.ctx.Err() != nil {
		return policy, err
	}
	for key, slot := range m.slots {
		if slot.policyRoot == project && (err != nil || policy.prohibits(slot.name)) {
			m.retireLocked(key, slot)
		}
	}
	return policy, err
}

func (m *extensionSupervisor) reconcilePolicies() {
	m.mu.Lock()
	owners := map[string]bool{}
	for _, slot := range m.slots {
		if slot.policyRoot != "" {
			owners[slot.policyRoot] = true
		}
	}
	m.mu.Unlock()
	for project := range owners {
		_, _ = m.reconcilePolicy(project)
	}
}
