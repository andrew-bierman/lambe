package symphony

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"

	"github.com/knadh/koanf/parsers/yaml"
	yamlnode "go.yaml.in/yaml/v3"

	"github.com/andrew-bierman/lambe/internal/config"
)

// LocalWorkflowPath is the untracked local override beside a workflow file:
// WORKFLOW.local.md beside WORKFLOW.md.
func LocalWorkflowPath(path string) string {
	return config.LocalPath(path)
}

// ReadWorkflow reads the workflow file at path and, when LocalWorkflowPath(path)
// exists, merges that file's front matter over it (see MergeLocalWorkflow).
// Without a local file the content is returned unchanged, so its Revision is
// the same as before. A base file that cannot be read is ErrMissingWorkflowFile.
func ReadWorkflow(path string) ([]byte, error) {
	content, err := os.ReadFile(path) // #nosec G304 -- path is operator configuration
	if err != nil {
		return nil, fmt.Errorf("%w: read workflow: %w", ErrMissingWorkflowFile, err)
	}
	localPath := LocalWorkflowPath(path)
	if _, err := os.Lstat(localPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return content, nil
		}
		return nil, fmt.Errorf("local workflow: %w", err)
	}
	if err := config.CheckLocalFile(localPath); err != nil {
		return nil, err
	}
	local, err := os.ReadFile(localPath) // #nosec G304 -- sibling of operator configuration, ownership checked above
	if err != nil {
		return nil, fmt.Errorf("local workflow: %w", err)
	}
	merged, err := MergeLocalWorkflow(content, local)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", localPath, err)
	}
	return merged, nil
}

// MergeLocalWorkflow layers the front matter of a WORKFLOW.local.md over a
// WORKFLOW.md. Mappings merge key by key, recursively; any other value,
// including a list such as gates.checks or fallback_harness, replaces the
// base value whole; gates.dir and gates.checks are alternatives, so setting
// either drops the other from the base. A key left empty (null) keeps the base value. As in the
// other override layers, another harness drops the base model, which was chosen
// for the base harness. A stage graph replaces the base graph under either of
// its keys, stages and dag. The prompt
// body always comes from base: a local file with a non-blank body is an error,
// because that text would otherwise be ignored. Front matter that sets nothing
// returns base unchanged.
func MergeLocalWorkflow(base, local []byte) ([]byte, error) {
	if len(local) > MaxWorkflowBytes {
		return nil, fmt.Errorf("local workflow is larger than %d bytes", MaxWorkflowBytes)
	}
	localFront, localBody, err := splitFrontMatter(local)
	if err != nil {
		return nil, err
	}
	if localFront == nil && len(bytes.TrimSpace(localBody)) > 0 {
		return nil, fmt.Errorf("%w: local workflow must start with --- front matter; only its front matter is read", ErrWorkflowParse)
	}
	if len(bytes.TrimSpace(localBody)) > 0 {
		return nil, fmt.Errorf("%w: local workflow has a prompt body; only its front matter is read, the prompt comes from WORKFLOW.md", ErrWorkflowParse)
	}
	overlay, err := parseFront(localFront, "local workflow")
	if err != nil {
		return nil, err
	}
	if !setsAnything(overlay) {
		return base, nil
	}
	baseFront, baseBody, err := splitFrontMatter(base)
	if err != nil {
		return nil, err
	}
	merged, err := parseFront(baseFront, "WORKFLOW.md")
	if err != nil {
		return nil, err
	}
	dropReplaced(merged, overlay)
	mergeFront(merged, overlay)
	front, err := yamlnode.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("encode merged workflow front matter: %w", err)
	}
	var out bytes.Buffer
	out.WriteString("---\n")
	out.Write(front)
	out.WriteString("---\n")
	out.Write(baseBody)
	if out.Len() > MaxWorkflowBytes {
		return nil, fmt.Errorf("merged workflow is larger than %d bytes", MaxWorkflowBytes)
	}
	return out.Bytes(), nil
}

// parseFront decodes one front-matter block into a map; an empty block is an
// empty map.
func parseFront(front []byte, name string) (map[string]any, error) {
	if len(strings.TrimSpace(string(front))) == 0 {
		return map[string]any{}, nil
	}
	parsed, err := yaml.Parser().Unmarshal(front)
	if err != nil {
		class := ErrWorkflowParse
		var doc yamlnode.Node
		if yamlnode.Unmarshal(front, &doc) == nil && len(doc.Content) > 0 && doc.Content[0].Kind != yamlnode.MappingNode {
			class = ErrFrontMatterNotMap
		}
		return nil, fmt.Errorf("%w: parse %s front matter: %w", class, name, err)
	}
	if parsed == nil { // only comments
		return map[string]any{}, nil
	}
	return parsed, nil
}

// setsAnything reports whether an overlay has at least one non-null value.
func setsAnything(overlay map[string]any) bool {
	for _, v := range overlay {
		if v != nil {
			return true
		}
	}
	return false
}

// dropReplaced removes the base settings that an overlay replaces by setting a
// different key.
func dropReplaced(base, overlay map[string]any) {
	if harness := overlay["harness"]; harness != nil && !reflect.DeepEqual(harness, base["harness"]) {
		delete(base, "model")
	}
	for key, alias := range map[string]string{"stages": "dag", "dag": "stages"} {
		if overlay[key] != nil {
			delete(base, alias)
		}
	}
	// gates.dir and gates.checks are alternative gate sources, and the layer
	// that sets either one decides which is used. Merging them key by key would
	// leave both set, which the workflow then rejects.
	if over, ok := overlay["gates"].(map[string]any); ok && (over["dir"] != nil || over["checks"] != nil) {
		if gates, ok := base["gates"].(map[string]any); ok {
			delete(gates, "dir")
			delete(gates, "checks")
		}
	}
}

// mergeFront merges src into dst: nested mappings merge recursively, null
// values are skipped, and everything else replaces.
func mergeFront(dst, src map[string]any) {
	for key, value := range src {
		if value == nil {
			continue
		}
		if srcMap, ok := value.(map[string]any); ok {
			if dstMap, ok := dst[key].(map[string]any); ok {
				mergeFront(dstMap, srcMap)
				continue
			}
		}
		dst[key] = value
	}
}
