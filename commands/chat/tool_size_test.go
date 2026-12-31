package chat

import (
	"encoding/json"
	"testing"
)

// maxToolDefinitionBytes caps the size of every tool definition together, as each request to the model carries
// them. A change that takes them past it does so on purpose, and raises the cap with it. They were 13,318 bytes
// before the tools were reworked in December 2026, 17,639 after, 20,253 with calculate and software_info, 25,945
// with shodan, 26,384 with software_info's products from CVEDB, 26,599 with shodan's trends, and
// 27,093 with get_message_stats' periods, rankings and times, when the cap was raised to leave room for changes.
const maxToolDefinitionBytes = 32000

func TestToolDefinitionsSize(t *testing.T) {
	definitions, err := json.Marshal(newToolRegistry().GetToolDefinitions())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the tool definitions are %d bytes", len(definitions))
	if len(definitions) > maxToolDefinitionBytes {
		t.Errorf("the tool definitions are %d bytes, over the cap of %d. Every request to the model carries them all: "+
			"keep descriptions tight, or raise the cap if the growth is worth it", len(definitions), maxToolDefinitionBytes)
	}
}
