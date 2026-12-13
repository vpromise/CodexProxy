package responses

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

var claudeToolNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// claudeToolNames maps qualified Responses tool identities to unique Claude
// tool names for one request, and back. The request and response translators
// build it from the same Responses JSON, so both sides agree.
type claudeToolNames struct {
	toClaude       map[string]string
	fromClaude     map[string]string
	uniqueChildren map[string]string
}

func buildClaudeToolNames(root gjson.Result) claudeToolNames {
	return buildClaudeToolNamesWithWinners(root, responsesToolWinners(root))
}

func buildClaudeToolNamesWithWinners(root gjson.Result, winners map[string]responsesToolDescriptor) claudeToolNames {
	m := claudeToolNames{toClaude: map[string]string{}, fromClaude: map[string]string{}}
	taken := map[string]bool{}
	var declared []string
	for _, d := range responsesToolDescriptors(root) {
		if w, ok := winners[d.name]; !ok || w.order != d.order {
			continue
		}
		switch d.toolType {
		case "function", "custom":
			declared = append(declared, d.name)
		default:
			m.assign(d.name, d.name, taken)
		}
	}
	// Bare child names are safe only when a single winning declaration owns
	// the name and no direct tool (or fully qualified name) shadows it.
	for _, d := range winners {
		if d.direct || d.childName == "" {
			continue
		}
		if _, shadowed := winners[d.childName]; shadowed {
			continue
		}
		if m.uniqueChildren == nil {
			m.uniqueChildren = make(map[string]string)
		}
		if _, seen := m.uniqueChildren[d.childName]; seen {
			m.uniqueChildren[d.childName] = ""
		} else {
			m.uniqueChildren[d.childName] = d.name
		}
	}
	m.allocate(declared, taken)
	m.allocate(responsesHistoryToolIdentities(root), taken)
	return m
}

func (m claudeToolNames) resolveBare(name string) string {
	if qualified := m.uniqueChildren[name]; qualified != "" {
		return qualified
	}
	return name
}

func (m claudeToolNames) responseIdentity(name string) string {
	return m.resolveBare(m.identity(strings.TrimSpace(name)))
}

// claudeName returns the Claude name for a qualified Responses identity.
func (m claudeToolNames) claudeName(identity string) string {
	if name, ok := m.toClaude[identity]; ok {
		return name
	}
	return sanitizeClaudeFunctionName(identity)
}

// identity returns the qualified Responses identity for a Claude name.
// Unknown names are returned unchanged.
func (m claudeToolNames) identity(claudeName string) string {
	if identity, ok := m.fromClaude[claudeName]; ok {
		return identity
	}
	return claudeName
}

func (m claudeToolNames) assign(identity, name string, taken map[string]bool) {
	m.toClaude[identity] = name
	m.fromClaude[name] = identity
	taken[name] = true
}

func (m claudeToolNames) allocate(identities []string, taken map[string]bool) {
	var changed []string
	seen := map[string]bool{}
	for _, id := range identities {
		if _, done := m.toClaude[id]; done || id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if claudeToolNamePattern.MatchString(id) && !taken[id] {
			m.assign(id, id, taken)
			continue
		}
		changed = append(changed, id)
	}
	count := map[string]int{}
	for _, id := range changed {
		count[sanitizeClaudeFunctionName(id)]++
	}
	var hashed []string
	for _, id := range changed {
		if base := sanitizeClaudeFunctionName(id); count[base] == 1 && !taken[base] {
			m.assign(id, base, taken)
		} else {
			hashed = append(hashed, id)
		}
	}
	sort.Strings(hashed)
	for _, id := range hashed {
		base := sanitizeClaudeFunctionName(id)
		if len(base) > 53 {
			base = base[:53]
		}
		for n := 0; ; n++ {
			seed := id
			if n > 0 {
				seed += "\x00" + strconv.Itoa(n)
			}
			sum := sha256.Sum256([]byte(seed))
			if name := base + "_" + hex.EncodeToString(sum[:])[:10]; !taken[name] {
				m.assign(id, name, taken)
				break
			}
		}
	}
}

// responsesHistoryToolIdentities lists qualified names of function_call and
// custom_tool_call items in input, in order.
func responsesHistoryToolIdentities(root gjson.Result) []string {
	var ids []string
	input := root.Get("input")
	if input.Exists() && input.IsArray() {
		input.ForEach(func(_, item gjson.Result) bool {
			switch item.Get("type").String() {
			case "function_call", "custom_tool_call":
				name := item.Get("name").String()
				if ns := strings.TrimSpace(item.Get("namespace").String()); ns != "" {
					name = qualifyResponsesNamespaceToolName(ns, name)
				}
				if name != "" {
					ids = append(ids, name)
				}
			}
			return true
		})
	}
	return ids
}

var claudeFunctionNameSanitizer = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

func sanitizeClaudeFunctionName(name string) string {
	name = claudeFunctionNameSanitizer.ReplaceAllString(name, "_")
	if len(name) > 64 {
		name = name[:64]
	}
	return name
}
