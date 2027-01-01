package specwizard

import (
	"strings"

	"github.com/paularlott/knot/internal/util"
	"go.yaml.in/yaml/v4"
)

// withSyncBlock carries the sync block of the original volumes (the sync
// project a template's spaces run), which the wizard does not edit, into
// volumes it built, unless they hold one already. Of an original that holds
// only comments, the comments are kept.
func withSyncBlock(volumes, original string) string {
	block := syncBlockNode(original)
	if block == nil {
		return withComments(volumes, original)
	}
	var root yaml.Node
	if strings.TrimSpace(volumes) != "" {
		if err := yaml.Unmarshal([]byte(volumes), &root); err != nil {
			return volumes
		}
	}
	mapping := docMappingNode(&root)
	if mapping == nil {
		mapping = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		root = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{mapping}}
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == "sync" {
			return volumes
		}
	}
	appendMappingEntry(mapping, "sync", block)
	out, err := yaml.Marshal(&root)
	if err != nil {
		return volumes
	}
	return string(out)
}

// withComments puts the comments of an original that holds nothing else above
// the volumes built; with none built the original is left as it is.
func withComments(volumes, original string) string {
	if strings.TrimSpace(original) == "" || !util.YAMLIsEmpty(original) {
		return volumes
	}
	if volumes == "" {
		return original
	}
	// Document markers are left out: volumes after one could be in a second
	// document, which is not read.
	lines := strings.Split(original, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimPrefix(strings.TrimPrefix(line, "---"), "...")
	}
	comments := strings.TrimSpace(strings.Join(lines, "\n"))
	if comments == "" {
		return volumes
	}
	return comments + "\n" + volumes
}

// syncBlockNode is the value of the volumes' sync key, nil when none.
func syncBlockNode(volumes string) *yaml.Node {
	if strings.TrimSpace(volumes) == "" {
		return nil
	}
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(volumes), &root); err != nil {
		return nil
	}
	mapping := docMappingNode(&root)
	if mapping == nil {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == "sync" {
			return mapping.Content[i+1]
		}
	}
	return nil
}
