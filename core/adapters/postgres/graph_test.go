package postgres

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/afterlune/lune/core/storage"
	graph "github.com/afterlune/luneGraph"
)

func TestDecodeGraphHeaderReportsLegacyFormat(t *testing.T) {
	payload, err := json.Marshal(struct {
		FormatVersion uint32
		RunID         string
		MachineID     string
		Revision      uint64
	}{FormatVersion: graph.CheckpointFormatVersion - 1, RunID: "run", MachineID: "definition", Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeGraphHeader("run", "definition", "1", payload); !errors.Is(err, storage.ErrGraphUpgradeRequired) {
		t.Fatalf("decodeGraphHeader error = %v, want ErrGraphUpgradeRequired", err)
	}
}
