package worldstate

import (
	"testing"

	"github.com/df-mc/dragonfly/server/block/cube"
)

// Items of a container are added to the block entity it has. A menu opened
// where there is none is left out, it used to crash.
func TestMergeBlockNBT(t *testing.T) {
	w := spawnTestWorld(t)
	chest, empty, unloaded := cube.Pos{40, 21, 50}, cube.Pos{41, 21, 50}, cube.Pos{4000, 21, 50}
	if err := w.SetBlockNBT(chest, map[string]any{"id": "Chest"}); err != nil {
		t.Fatal(err)
	}
	for pos, want := range map[cube.Pos]bool{chest: true, empty: false, unloaded: false} {
		saved, err := w.MergeBlockNBT(pos, map[string]any{"Items": []any{}})
		if err != nil || saved != want {
			t.Errorf("%v: saved %v, err %v, want %v", pos, saved, err, want)
		}
	}
	chunkPos, _ := cubePosInChunk(chest)
	ch, _, err := w.loadChunkLocked(chunkPos)
	if err != nil {
		t.Fatal(err)
	}
	if got := ch.BlockEntities[chest]; got["id"] != "Chest" || got["Items"] == nil {
		t.Errorf("chest: %v", got)
	}
	if got, ok := ch.BlockEntities[empty]; ok {
		t.Errorf("block entity made up: %v", got)
	}
}
