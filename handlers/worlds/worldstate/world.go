package worldstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/bedrock-tool/bedrocktool/handlers/worlds/entity"
	"github.com/bedrock-tool/bedrocktool/locale"
	"github.com/bedrock-tool/bedrocktool/ui/messages"
	"github.com/bedrock-tool/bedrocktool/utils"
	"github.com/bedrock-tool/bedrocktool/utils/behaviourpack"
	"github.com/bedrock-tool/bedrocktool/utils/proxy"
	"github.com/bedrock-tool/bedrocktool/utils/resourcepack"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/df-mc/dragonfly/server/world/mcdb"
	"github.com/df-mc/goleveldb/leveldb"
	"github.com/df-mc/goleveldb/leveldb/opt"
	"github.com/go-gl/mathgl/mgl32"
	"github.com/google/uuid"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/nbt"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/sandertv/gophertunnel/minecraft/resource"
	"github.com/sirupsen/logrus"
	"golang.org/x/exp/maps"
)

type resourcePackDependency struct {
	UUID    string `json:"pack_id"`
	Version [3]int `json:"version"`
}

type World struct {
	// closed when this world is done
	ctx       context.Context
	cancelCtx context.CancelCauseFunc

	// called when a chunk is added
	ChunkFunc func(pos world.ChunkPos, ch *chunk.Chunk)

	BlockRegistry world.BlockRegistry
	BiomeRegistry *world.BiomeRegistry

	dimension            world.Dimension
	dimRange             cube.Range
	dimensionDefinitions map[int]protocol.DimensionDefinition
	StoredChunks         map[world.ChunkPos]struct{}

	stateLock sync.Mutex
	memState  *memoryState
	provider  *mcdb.DB
	onceOpen  sync.Once
	opened    bool
	// access to states

	ResourcePacks     []resource.Pack
	resourcePacksDone chan error
	// resourcePacksCopied is closed once addResourcePacks, run in the
	// background when the world is first stored, has written the packs
	// into the world's folder (see Rename).
	resourcePacksCopied chan struct{}

	players map[uuid.UUID]*player

	// maps held by item frames and containers, per chunk
	mapRefs  map[world.ChunkPos]*chunkMaps
	seenMaps map[int64]struct{}
	// OnMapSeen is called (with the world locked) the first time a chunk
	// shows a map in an item frame or container.
	OnMapSeen func(id int64)

	// StartPos is where the player was when this world started (with the
	// eye height, as in packets).
	StartPos mgl32.Vec3
	spawn    mgl32.Vec3
	spawnSet bool

	// Generator is what fills the chunks that weren't saved.
	Generator Generator
	timeSync  time.Time
	time      int
	Name      string
	Folder    string

	UseHashedRids    bool
	blockUpdatesLock sync.Mutex
	blockUpdates     map[world.ChunkPos][]blockUpdate
	onChunkUpdate    func(pos world.ChunkPos, chunk *chunk.Chunk)
	IgnoredChunks    map[world.ChunkPos]bool

	log *logrus.Entry
}

type blockUpdate struct {
	rid   uint32
	pos   protocol.BlockPos
	layer uint8
}

type Map struct {
	Decorations       []any            `nbt:"decorations"`
	Dimension         uint8            `nbt:"dimension"`
	Height            int16            `nbt:"height"`
	Width             int16            `nbt:"width"`
	MapID             int64            `nbt:"mapId"`
	Scale             uint8            `nbt:"scale"`
	UnlimitedTracking bool             `nbt:"unlimitedTracking"`
	ZCenter           int32            `nbt:"zCenter"`
	XCenter           int32            `nbt:"xCenter"`
	FullyExplored     bool             `nbt:"fullyExplored"`
	ParentMapId       int64            `nbt:"parentMapId"`
	Colors            [0xffff + 1]byte `nbt:"colors"`
	MapLocked         bool             `nbt:"mapLocked"`
}

func New(ctx context.Context, dimensionDefinitions map[int]protocol.DimensionDefinition, onChunkUpdate func(pos world.ChunkPos, chunk *chunk.Chunk)) (*World, error) {
	ctxw, cancel := context.WithCancelCause(ctx)
	w := &World{
		ctx:       ctxw,
		cancelCtx: cancel,

		StoredChunks:         make(map[world.ChunkPos]struct{}),
		dimensionDefinitions: dimensionDefinitions,
		memState:             newWorldState(),
		players:              make(map[uuid.UUID]*player),
		mapRefs:              make(map[world.ChunkPos]*chunkMaps),
		seenMaps:             make(map[int64]struct{}),
		blockUpdates:         make(map[world.ChunkPos][]blockUpdate),
		onChunkUpdate:        onChunkUpdate,
		IgnoredChunks:        make(map[world.ChunkPos]bool),
		log:                  logrus.WithFields(logrus.Fields{"part": "world"}),
	}

	return w, nil
}

func (w *World) storeMemToProvider() error {
	if len(w.memState.chunks) == 0 {
		return nil
	}
	if w.provider == nil {
		w.log.Debugf("Opening provider in %s", w.Folder)
		utils.RemoveTree(w.Folder)
		os.MkdirAll(w.Folder, 0o777)
		provider, err := w.openProvider(w.Folder)
		if err != nil {
			return err
		}
		w.provider = provider

		w.resourcePacksDone = make(chan error)
		w.resourcePacksCopied = make(chan struct{})
		go func() {
			defer close(w.resourcePacksDone)
			defer close(w.resourcePacksCopied)
			err := w.addResourcePacks()
			if err != nil {
				w.resourcePacksDone <- err
			}
		}()
	}

	for pos, ch := range w.memState.chunks {
		// dont put empty chunks in the world db, keep them in memory
		empty := true
		for _, sc := range ch.Sub() {
			if !sc.Empty() {
				empty = false
				break
			}
		}
		if empty {
			continue
		}

		var blockEntities []chunk.BlockEntity
		for pos, ent := range ch.BlockEntities {
			blockEntities = append(blockEntities, chunk.BlockEntity{
				Pos:  pos,
				Data: ent,
			})
		}

		err := w.provider.StoreColumn(pos, w.dimension, &chunk.Column{
			Chunk:         ch.Chunk,
			BlockEntities: blockEntities,
		})
		if err != nil {
			w.log.Error("StoreColumn", err)
		}
		delete(w.memState.chunks, pos)
	}
	return nil
}

func (w *World) Dimension() world.Dimension {
	return w.dimension
}

func (w *World) SetDimension(dim world.Dimension) {
	w.dimension = dim

	w.dimRange = dim.Range()
	id, _ := world.DimensionID(dim)
	if d, ok := w.dimensionDefinitions[id]; ok {
		w.dimRange = cube.Range{
			int(d.MinimumY), int(d.HeightRange) - 1,
		}
	}
}

func (w *World) Range() cube.Range {
	return w.dimRange
}

func (w *World) SetTime(real time.Time, ingame int) {
	w.timeSync = real
	w.time = ingame
}

func (w *World) StoreChunk(pos world.ChunkPos, ch *Chunk) (err error) {
	w.stateLock.Lock()
	defer w.stateLock.Unlock()
	return w.storeChunkLocked(pos, ch)
}

func (w *World) storeChunkLocked(pos world.ChunkPos, ch *Chunk) (err error) {
	var empty = true
	for _, sub := range ch.Sub() {
		if !sub.Empty() {
			empty = false
			break
		}
	}
	if !empty {
		w.StoredChunks[pos] = struct{}{}
		w.onChunkUpdate(pos, ch.Chunk)
		// only start saving once a non empty chunk is received
		w.onceOpen.Do(func() {
			go func() {
				t := time.NewTicker(10 * time.Second)
				for {
					select {
					case <-w.ctx.Done():
						return
					case <-t.C:
						w.stateLock.Lock()
						w.applyBlockUpdates()
						w.storeMemToProvider()
						w.stateLock.Unlock()
					}
				}
			}()
		})
	}
	w.memState.StoreChunk(pos, ch)
	w.scanMapsLocked(pos, ch)
	return nil
}

func (w *World) LoadChunk(pos world.ChunkPos) (*Chunk, bool, error) {
	w.stateLock.Lock()
	defer w.stateLock.Unlock()
	return w.loadChunkLocked(pos)
}

func (w *World) loadChunkLocked(pos world.ChunkPos) (*Chunk, bool, error) {
	if ch, ok := w.memState.chunks[pos]; ok {
		return ch, true, nil
	}

	if w.provider != nil {
		ch, err := w.provider.LoadColumn(pos, w.dimension)
		if err != nil {
			if errors.Is(err, leveldb.ErrNotFound) {
				return nil, false, nil
			}
			return nil, false, err
		}
		// cache
		blockEntities := make(map[cube.Pos]map[string]any)
		for _, ent := range ch.BlockEntities {
			blockEntities[ent.Pos] = ent.Data
		}
		ret := &Chunk{
			Chunk:         ch.Chunk,
			BlockEntities: blockEntities,
		}
		w.memState.chunks[pos] = ret
		return ret, true, nil
	}

	return nil, false, nil
}

func (w *World) QueueBlockUpdate(pos protocol.BlockPos, ridTo uint32, layer uint8) {
	cp := world.ChunkPos{pos.X() >> 4, pos.Z() >> 4}
	w.blockUpdatesLock.Lock()
	defer w.blockUpdatesLock.Unlock()
	w.blockUpdates[cp] = append(w.blockUpdates[cp], blockUpdate{rid: ridTo, pos: pos, layer: layer})
}

func (w *World) SetBlockNBT(pos cube.Pos, nbt map[string]any) error {
	w.stateLock.Lock()
	defer w.stateLock.Unlock()
	chunkPos, _ := cubePosInChunk(pos)

	ch, ok, err := w.loadChunkLocked(chunkPos)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	ch.BlockEntities[pos] = nbt
	return w.storeChunkLocked(chunkPos, ch)
}

// MergeBlockNBT adds nbt to the block entity at pos. It returns false if
// there is none: a menu may be opened where the world has no container.
func (w *World) MergeBlockNBT(pos cube.Pos, nbt map[string]any) (bool, error) {
	w.stateLock.Lock()
	defer w.stateLock.Unlock()
	chunkPos, _ := cubePosInChunk(pos)

	ch, ok, err := w.loadChunkLocked(chunkPos)
	if err != nil || !ok {
		return false, err
	}
	existing := ch.BlockEntities[pos]
	if existing == nil {
		return false, nil
	}
	maps.Copy(existing, nbt)
	return true, w.storeChunkLocked(chunkPos, ch)
}

func (w *World) StoreEntity(id entity.RuntimeID, es *entity.Entity) {
	w.stateLock.Lock()
	defer w.stateLock.Unlock()
	w.memState.StoreEntity(id, es)
}

func (w *World) StoreMap(m *packet.ClientBoundMapItemData) {
	w.stateLock.Lock()
	defer w.stateLock.Unlock()
	w.memState.StoreMap(m)
}

func (w *World) GetEntityRuntimeID(id entity.UniqueID) entity.RuntimeID {
	return w.memState.uniqueIDsToRuntimeIDs[id]
}

var ErrIgnoreEntity = errors.New("ignore entity")

func (w *World) ActEntity(id entity.RuntimeID, create bool, fn func(ent *entity.Entity) error) error {
	w.stateLock.Lock()
	defer w.stateLock.Unlock()
	var new bool
	ent := w.memState.GetEntity(id)
	if ent == nil {
		if !create {
			return nil
		}
		ent = &entity.Entity{
			RuntimeID:            id,
			Inventory:            make(map[byte]map[byte]protocol.ItemInstance),
			Metadata:             make(map[uint32]any),
			Properties:           make(map[string]any),
			PropertiesOverridden: make(map[string]any),
			DeletedDistance:      -1,
		}
		new = true
	}
	err := fn(ent)
	if err == ErrIgnoreEntity {
		return nil
	}
	if err != nil {
		return err
	}
	if new {
		w.memState.StoreEntity(id, ent)
	}
	return nil
}

func (w *World) PlayerMove(playerPos mgl32.Vec3, entityRenderDistance float32, teleport int) {
	// all entities that are deleted and in the entity render range:
	// update distance they were *not* seen at to the current distance
	for _, ent := range w.memState.entities {
		if teleport > 0 && ent.DeletedDistance == -1 {
			ent.LastTeleport = teleport
		}

		if ent.DeletedDistance > 0 && entityRenderDistance != 0 {
			dist3d := ent.Position.Sub(playerPos).Len()
			if dist3d < entityRenderDistance+3 {
				ent.DeletedDistance = min(dist3d, ent.DeletedDistance)
			}
		}
	}
}

// KeepRemovedSince takes entities the server removed since t as still in
// the world, so entity culling keeps them: when we leave a world, the
// server removes everything in it, wherever it was.
func (w *World) KeepRemovedSince(t time.Time) {
	for _, ent := range w.memState.entities {
		if ent.DeletedDistance > 0 && !ent.DeletedAt.Before(t) {
			ent.DeletedDistance = -1
		}
	}
}

func entityCull(ent *entity.Entity, entityRenderDistance float32, diffOut *float32) bool {
	if ent.DeletedDistance > 0 && entityRenderDistance != 0 {
		diff := math.Abs(float64(ent.DeletedDistance - entityRenderDistance))
		return diff > 5
	}
	return false
}

func (w *World) EntityCounts(entityRenderDistance float32) (total, active int) {
	total = len(w.memState.entities)
	active = total
	for _, ent := range w.memState.entities {
		if entityCull(ent, entityRenderDistance, nil) {
			active -= 1
		}
	}
	return
}

func (w *World) AddEntityLink(el protocol.EntityLink) {
	w.memState.AddEntityLink(el)
}

func blockPosInChunk(bp protocol.BlockPos) (x uint8, y int16, z uint8) {
	return uint8(bp.X() % 16), int16(bp.Y()), uint8(bp.Z() % 16)
}

func (w *World) BlockByID(rid uint32) (runtimeID uint32, name string, properties map[string]any, found bool) {
	if w.UseHashedRids {
		var ok bool
		rid, ok = w.BlockRegistry.HashToRuntimeID(rid)
		if !ok {
			w.log.Warn(locale.Loc("worlds_block_hash_missing", nil))
		}
	}
	name, properties, found = w.BlockRegistry.RuntimeIDToState(rid)
	return rid, name, properties, found
}

func (w *World) applyBlockUpdates() {
	w.blockUpdatesLock.Lock()
	defer w.blockUpdatesLock.Unlock()
	for pos, updates := range w.blockUpdates {
		delete(w.blockUpdates, pos)
		ch, ok, err := w.loadChunkLocked(world.ChunkPos(pos))
		if !ok {
			w.log.Warn(locale.Loc("worlds_chunk_update_missing", locale.Strmap{"Pos": pos}))
			continue
		}
		if err != nil {
			w.log.Warn(locale.Loc("worlds_chunk_load_failed", locale.Strmap{"Pos": pos, "Err": err}))
			continue
		}

		for _, update := range updates {
			x, y, z := blockPosInChunk(update.pos)
			ch.SetBlock(x, y, z, update.layer, update.rid)
		}
		err = w.storeChunkLocked(pos, ch)
		if err != nil {
			w.log.Warn(locale.Loc("worlds_chunk_store_failed", locale.Strmap{"Pos": pos, "Err": err}))
			continue
		}
	}
}

func (w *World) Open(name string, folder string) {
	w.stateLock.Lock()
	defer w.stateLock.Unlock()
	w.Name = name
	w.Folder = folder

	if w.opened {
		panic("trying to open already opened world")
	}
	w.opened = true
}

// openProvider opens the world's database in folder.
func (w *World) openProvider(folder string) (*mcdb.DB, error) {
	return mcdb.Config{
		Log: slog.Default(),
		LDBOptions: &opt.Options{
			Compression: opt.DefaultCompression,
		},
		Blocks: w.BlockRegistry,
	}.Open(folder)
}

// renameTries is how often renameFolder tries, waiting twice as long each
// time from renameWait: on Windows, another program (often an antivirus
// scanning the files the database just closed) can hold a file in the
// folder for a moment, and the rename is refused until it lets go.
const (
	renameTries = 4
	renameWait  = 50 * time.Millisecond
)

func renameFolder(from, to string) (err error) {
	wait := renameWait
	for i := range renameTries {
		if i > 0 {
			time.Sleep(wait)
			wait *= 2
		}
		if err = os.Rename(from, to); err == nil {
			return nil
		}
	}
	return err
}

// lockWhenPacksCopied takes stateLock once the world's resource packs are
// no longer being copied into its folder. A folder can't be moved while
// files in it are open (Windows refuses: "Access is denied"), and the copy
// takes seconds for a server with many packs. It waits without the lock, so
// the packet loop keeps storing chunks meanwhile.
func (w *World) lockWhenPacksCopied() {
	for {
		w.stateLock.Lock()
		copied := w.resourcePacksCopied
		if copied == nil {
			return
		}
		select {
		case <-copied:
			return
		default:
		}
		w.stateLock.Unlock()
		<-copied
	}
}

// Rename gives the world a new name and moves its folder to match. The
// database is closed for the move and always opened again: in the new
// folder, or in the old one when the folder can't be moved. The world then
// still takes the new name, and the error says its folder kept the old one.
func (w *World) Rename(name, folder string) error {
	w.lockWhenPacksCopied()
	defer w.stateLock.Unlock()

	if errors.Is(context.Cause(w.ctx), errFinished) {
		return fmt.Errorf("%s is already saved", w.Name)
	}

	if folder == w.Folder {
		w.Name = name
		return nil
	}
	if w.provider == nil {
		os.RemoveAll(folder)
		w.Folder = folder
		w.Name = name
		return nil
	}

	if err := w.provider.Close(); err != nil {
		return err
	}
	os.RemoveAll(folder)
	moveErr := renameFolder(w.Folder, folder)
	if moveErr == nil {
		w.Folder = folder
	}
	provider, err := w.openProvider(w.Folder)
	if err != nil {
		return fmt.Errorf("reopening the world in %s: %w", w.Folder, err)
	}
	w.provider = provider
	w.Name = name
	if moveErr != nil {
		return fmt.Errorf("the world keeps its folder %s: %w", w.Folder, moveErr)
	}
	return nil
}

var errFinished = errors.New("finished")

// SaveOptions are the extras a save can do.
type SaveOptions struct {
	// KeepPlayer says which other players are saved (as entities drawn with
	// their skins); nil saves none.
	KeepPlayer func(uuid.UUID) bool
	// NPCPlayer says which players the server made up (Hive's NPCs): they
	// stand where they were put, without gravity, so they don't fall.
	NPCPlayer   func(uuid.UUID) bool
	PlayerSkins map[uuid.UUID]*protocol.Skin
	// Hive turns sheep into hive:text, as Hive's pack does.
	Hive bool
	// KnownMaps are maps received while earlier worlds were captured, added
	// when this world's item frames or containers hold them.
	KnownMaps map[int64]*Map
	// FormImages are the images recorded forms show from URLs, by URL,
	// with the texture path the pack's script shows each from.
	FormImages map[string]string
}

// playerNPCComponents make a saved player like the game's player, without
// moving on its own: its family (so player-only seats and filters take
// it), its name always shown, hidden when invisible, gravity and collision,
// and 20 health it can lose. NPC players get npcPlayerComponents instead.
var playerNPCComponents = map[string]any{
	"minecraft:type_family":              map[string]any{"family": []string{"player", "bedrocktool_player"}},
	"minecraft:nameable":                 map[string]any{"always_show": true, "allow_name_tag_renaming": false},
	"minecraft:is_hidden_when_invisible": map[string]any{},
	"minecraft:physics":                  map[string]any{"has_gravity": true, "has_collision": true},
	"minecraft:health":                   map[string]any{"value": 20, "max": 20},
	"minecraft:persistent":               map[string]any{},
}

// npcPlayerComponents are playerNPCComponents for a player the server made
// up (Hive's NPCs): no gravity, so one placed in the air (on a ledge, in a
// car) stays where the server had it instead of falling.
var npcPlayerComponents = func() map[string]any {
	c := maps.Clone(playerNPCComponents)
	c["minecraft:physics"] = map[string]any{"has_gravity": false, "has_collision": true}
	return c
}()

func (w *World) Save(
	player proxy.Player, playerData map[string]any,
	behaviorPack *behaviourpack.Pack,
	excludedMobs []string,
	opts SaveOptions,
	gameData minecraft.GameData, serverName string,
	entityCulling bool, entityRenderDistance float32,
) error {
	spawnPos := cube.Pos{int(player.Position.X()), int(player.Position.Y()), int(player.Position.Z())}

	w.Spawn() // while the chunks can still be read

	w.stateLock.Lock()
	players := w.preparePlayers(func(id uuid.UUID) bool {
		return opts.KeepPlayer != nil && opts.PlayerSkins[id] != nil && opts.KeepPlayer(id)
	})
	var sheep, tags int
	if opts.Hive {
		sheep, tags = w.convertHiveSheep()
	}
	w.importMapsLocked(opts.KnownMaps)
	mounts := w.mountSeatsLocked()
	w.stateLock.Unlock()

	// Custom entities something rides need seats, or the game can't put
	// the rider back on when the world loads.
	for id, seats := range mounts {
		behaviorPack.AddComponents(id, map[string]any{"minecraft:rideable": rideable(seats)})
	}

	// The world's own resource pack: saved players, and hive:text's client
	// entity (Hive's packs are encrypted and left out).
	var playerResourcePack *resourcepack.Pack
	if tags > 0 {
		w.log.Info(locale.Loc("worlds_hive_name_tags", locale.Strmap{"Tags": tags, "Entity": HiveTextEntity, "Sheep": sheep}))
		behaviorPack.AddEntityDefinition(HiveTextEntity, HiveTextFormatVersion, HiveTextComponents, HiveTextGroups, HiveTextEvents)
		playerResourcePack = resourcepack.New()
		playerResourcePack.Files["entity/hive_text.entity.json"], _ = json.Marshal(HiveTextClientEntity)
	}

	if len(players) > 0 {
		var playerEntities []resourcepack.EntityPlayer
		for _, p := range players {
			behaviorPack.AddEntity(p.Identifier, nil, p.Metadata, nil)
			components := playerNPCComponents
			if opts.NPCPlayer != nil && opts.NPCPlayer(p.UUID) {
				components = npcPlayerComponents
			}
			behaviorPack.AddComponents(p.Identifier, components)
			playerEntities = append(playerEntities, p.EntityPlayer)
		}
		w.log.Info(locale.Locm("worlds_saving_players", nil, len(players)))

		if playerResourcePack == nil {
			playerResourcePack = resourcepack.New()
		}
		err := playerResourcePack.MakePlayers(playerEntities, opts.PlayerSkins)
		if err != nil {
			return err
		}
	}

	// Images the recorded forms show from URLs, at the texture paths the
	// pack's script shows them from, in a pack of their own: every world of
	// a session has the same menus, so merged worlds share one copy.
	var formImagePack *resourcepack.Pack
	if len(opts.FormImages) > 0 {
		files := fetchFormImages(context.Background(), opts.FormImages, w.log)
		if len(files) > 0 {
			formImagePack = resourcepack.New()
			h := &formImagePack.Manifest.Header
			h.Name = "bedrocktool form images"
			h.Description = "Images the server's menus showed, for the recorded menus"
			h.UUID = uuid.MustParse(utils.RandSeededUUID(serverName + "_form_images"))
			formImagePack.Manifest.Modules[0].UUID = utils.RandSeededUUID(serverName + "_form_images_module")
			formImagePack.Manifest.Modules[0].Description = h.Description
			maps.Copy(formImagePack.Files, files)
		}
		w.log.Infof("form images: %d of %d saved", len(files), len(opts.FormImages))
	}

	err := w.finalizeProvider(
		playerData,
		excludedMobs,
		spawnPos,
		gameData,
		behaviorPack.HasBlocks() || behaviorPack.HasItems(),
		entityCulling,
		entityRenderDistance,
	)
	if err != nil {
		return err
	}

	additionalPacks := func(fs utils.WriterFS) ([]addedPack, error) {
		var headers []addedPack

		if behaviorPack.HasContent() {
			packFolder := path.Join("behavior_packs", utils.FormatPackName(serverName))
			for _, p := range w.ResourcePacks {
				behaviorPack.CheckAddLink(p)
			}
			if err = behaviorPack.Save(utils.SubFS(fs, packFolder)); err != nil {
				return nil, err
			}
			headers = append(headers, addedPack{
				BehaviorPack: true,
				Header:       &behaviorPack.Manifest.Header,
			})
		}

		if playerResourcePack != nil {
			// Named after its ID, so a world copied over an older one gets
			// this pack beside the old one, not mixed into it.
			packFolder := path.Join("resource_packs", "bedrocktool_players_"+playerResourcePack.Manifest.Header.UUID.String()[:8])
			if err := playerResourcePack.WriteToFS(utils.SubFS(fs, packFolder)); err != nil {
				return nil, err
			}
			headers = append(headers, addedPack{
				BehaviorPack: false,
				Header:       &playerResourcePack.Manifest.Header,
			})
		}

		if formImagePack != nil {
			if err := formImagePack.WriteToFS(utils.SubFS(fs, path.Join("resource_packs", "bedrocktool_forms"))); err != nil {
				return nil, err
			}
			headers = append(headers, addedPack{
				BehaviorPack: false,
				Header:       &formImagePack.Manifest.Header,
			})
		}

		return headers, nil
	}

	if err = w.finalizePacks(additionalPacks); err != nil {
		return err
	}

	return nil
}

func (w *World) finalizeProvider(
	playerData map[string]any,
	excludedMobs []string,
	spawn cube.Pos,
	gd minecraft.GameData,
	experimental bool,
	entityCulling bool,
	entityRenderDistance float32,
) error {
	w.stateLock.Lock()
	defer w.stateLock.Unlock()
	w.cancelCtx(errFinished)

	messages.SendEvent(&messages.EventProcessingWorldUpdate{
		WorldName: w.Name,
		State:     "Storing Chunks",
	})

	w.applyBlockUpdates()
	err := w.storeMemToProvider()
	if err != nil {
		return err
	}

	messages.SendEvent(&messages.EventProcessingWorldUpdate{
		WorldName: w.Name,
		State:     "Storing Entities",
	})

	logrus.Tracef("entityRenderDistance: %.5f", entityRenderDistance)

	chunkEntities := make(map[world.ChunkPos][]chunk.Entity)
	for _, ent := range w.memState.entities {
		var ignore bool
		for _, ex := range excludedMobs {
			if ok, err := path.Match(ex, ent.EntityType); ok {
				w.log.Debugf("Excluding: %s %v", ent.EntityType, ent.Position)
				ignore = true
				break
			} else if err != nil {
				w.log.Warn(err)
			}
		}
		if ignore {
			continue
		}

		var diff float32
		// Hive's name tags stay, even ones Hive took away in front of us
		shouldCull := ent.EntityType != HiveTextEntity && entityCull(ent, entityRenderDistance, &diff)

		if shouldCull {
			if entityCulling {
				logrus.Tracef("dropping entity %s, dist: %.5f diff: %.5f", ent.EntityType, ent.DeletedDistance, diff)
				continue
			} else {
				ent.Tags = append(ent.Tags, "removed")
			}
		}
		cp := world.ChunkPos{int32(ent.Position.X()) >> 4, int32(ent.Position.Z()) >> 4}
		links := maps.Keys(w.memState.entityLinks[ent.UniqueID])
		ce := ent.ToChunkEntity(links)
		w.writeEquipment(ent, ce.Data)
		chunkEntities[cp] = append(chunkEntities[cp], ce)
	}

	for cp, v := range chunkEntities {
		err := w.provider.StoreEntities(cp, w.dimension, v)
		if err != nil {
			w.log.Error(err)
		}
	}

	err = w.provider.SaveLocalPlayerData(playerData)
	if err != nil {
		return err
	}

	ldb := w.provider.LDB()
	for id, m := range w.memState.maps {
		d, err := nbt.MarshalEncoding(m, nbt.LittleEndian)
		if err != nil {
			return err
		}
		err = ldb.Put([]byte(fmt.Sprintf("map_%d", id)), d, nil)
		if err != nil {
			return err
		}
	}

	// write metadata
	s := w.provider.Settings()
	s.Spawn = spawn
	s.Name = w.Name

	// set gamerules
	ld := w.provider.LevelDat()
	ld.CheatsEnabled = true
	ld.RandomSeed = int64(gd.WorldSeed)
	for _, gr := range gd.GameRules {
		switch strings.ToLower(gr.Name) {
		case "commandblockoutput":
			ld.CommandBlockOutput = gr.Value.(bool)
		case "maxcommandchainlength":
			ld.MaxCommandChainLength = int32(gr.Value.(uint32))
		case "commandblocksenabled":
			//ld.CommandsEnabled = gr.Value.(bool)
		case "dodaylightcycle":
			ld.DoDayLightCycle = gr.Value.(bool)
		case "doentitydrops":
			ld.DoEntityDrops = gr.Value.(bool)
		case "dofiretick":
			ld.DoFireTick = gr.Value.(bool)
		case "domobloot":
			ld.DoMobLoot = gr.Value.(bool)
		case "domobspawning":
			ld.DoMobSpawning = gr.Value.(bool)
		case "dotiledrops":
			ld.DoTileDrops = gr.Value.(bool)
		case "doweathercycle":
			ld.DoWeatherCycle = gr.Value.(bool)
		case "drowningdamage":
			ld.DrowningDamage = gr.Value.(bool)
		case "doinsomnia":
			ld.DoInsomnia = gr.Value.(bool)
		case "falldamage":
			ld.FallDamage = gr.Value.(bool)
		case "firedamage":
			ld.FireDamage = gr.Value.(bool)
		case "keepinventory":
			ld.KeepInventory = gr.Value.(bool)
		case "mobgriefing":
			ld.MobGriefing = gr.Value.(bool)
		case "pvp":
			ld.PVP = gr.Value.(bool)
		case "showcoordinates":
			ld.ShowCoordinates = gr.Value.(bool)
		case "naturalregeneration":
			ld.NaturalRegeneration = gr.Value.(bool)
		case "tntexplodes":
			ld.TNTExplodes = gr.Value.(bool)
		case "sendcommandfeedback":
			ld.SendCommandFeedback = gr.Value.(bool)
		case "randomtickspeed":
			ld.RandomTickSpeed = int32(gr.Value.(uint32))
		case "doimmediaterespawn":
			ld.DoImmediateRespawn = gr.Value.(bool)
		case "showdeathmessages":
			ld.ShowDeathMessages = gr.Value.(bool)
		case "functioncommandlimit":
			ld.FunctionCommandLimit = int32(gr.Value.(uint32))
		case "spawnradius":
			ld.SpawnRadius = int32(gr.Value.(uint32))
		case "showtags":
			ld.ShowTags = gr.Value.(bool)
		case "freezedamage":
			ld.FreezeDamage = gr.Value.(bool)
		case "respawnblocksexplode":
			ld.RespawnBlocksExplode = gr.Value.(bool)
		case "showbordereffect":
			ld.ShowBorderEffect = gr.Value.(bool)
		case "recipesunlock":
			ld.RecipesUnlock = gr.Value.(bool)
		case "dolimitedcrafting":
			ld.DoLimitedCrafting = gr.Value.(bool)
		case "showdaysplayed":
			ld.ShowDaysPlayed = gr.Value.(bool)
		case "showrecipemessages":
			ld.ShowRecipeMessages = gr.Value.(bool)
		case "playerssleepingpercentage":
			ld.PlayersSleepingPercentage = int32(gr.Value.(uint32))
		case "projectilescanbreakblocks":
			ld.ProjectilesCanBreakBlocks = gr.Value.(bool)
		case "tntexplosiondropdecay":
			ld.TNTExplosionDropDecay = gr.Value.(bool)
		default:
			w.log.Warn(locale.Loc("unknown_gamerule", locale.Strmap{"Name": gr.Name}))
		}
	}

	applyGenerator(ld, w.Generator)
	if w.Generator == GeneratorVoid {
		// No mobs spawning into a void world, whatever the server had.
		ld.DoMobSpawning = false
	}

	ld.RandomTickSpeed = 0
	s.CurrentTick = gd.Time

	ticksSince := int64(time.Since(w.timeSync)/time.Millisecond) / 50
	s.Time = int64(w.time)
	if ld.DoDayLightCycle {
		s.Time += ticksSince
		s.TimeCycle = true
	}

	if experimental {
		if ld.Experiments == nil {
			ld.Experiments = map[string]any{}
		}
		ld.Experiments["data_driven_items"] = true
		ld.Experiments["experiments_ever_used"] = true
		ld.Experiments["saved_with_toggled_experiments"] = true
		ld.Experiments["upcoming_creator_features"] = true
	}

	w.provider.SaveSettings(s)
	return w.provider.Close()
}
