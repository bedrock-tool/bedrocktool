package worlds

import (
	"archive/zip"
	"context"
	"fmt"
	"image/png"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/bedrock-tool/bedrocktool/handlers/worlds/entity"
	"github.com/bedrock-tool/bedrocktool/handlers/worlds/scripting"
	"github.com/bedrock-tool/bedrocktool/handlers/worlds/uirecord"
	"github.com/bedrock-tool/bedrocktool/handlers/worlds/worldstate"
	"github.com/bedrock-tool/bedrocktool/locale"
	"github.com/bedrock-tool/bedrocktool/ui/messages"
	"github.com/bedrock-tool/bedrocktool/utils"
	"github.com/bedrock-tool/bedrocktool/utils/behaviourpack"
	"github.com/bedrock-tool/bedrocktool/utils/proxy"
	"github.com/bedrock-tool/bedrocktool/utils/resourcepack"
	"github.com/google/uuid"

	"github.com/df-mc/dragonfly/server/world"
	_ "github.com/df-mc/dragonfly/server/world/biome"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
	"github.com/sirupsen/logrus"
)

type WorldSettings struct {
	Generator       worldstate.Generator
	SaveImage       bool
	SaveEntities    bool
	SaveInventories bool
	ExcludedMobs    []string
	ChunkRadius     int32
	Script          string
	Players         bool
	MapArt          bool
	BlockUpdates    bool
	EntityCulling   bool
	RecordUI        bool
	// MergeDimensions saves every world after the first into the first,
	// as a custom dimension.
	MergeDimensions bool
}

type serverState struct {
	serverName      string
	useHashedRids   bool
	haveStartGame   bool
	worldCounter    int
	worldName       string
	realChunkRadius int32

	biomes *world.BiomeRegistry
	blocks world.BlockRegistry
	// formImages is the recorded forms' URL images (url -> texture path)
	// when the menu recorder's script was last put in the pack.
	formImages map[string]string

	behaviorPack *behaviourpack.Pack
	resourcePack *resourcepack.Pack

	customBlocks         []protocol.BlockEntry
	openItemContainers   map[byte]*itemContainer
	playerInventory      []protocol.ItemInstance
	dimensions           map[int]protocol.DimensionDefinition
	playerSkins          map[uuid.UUID]*protocol.Skin
	playerXUIDs          map[uuid.UUID]string
	scriptPlayerKeep     map[uuid.UUID]bool
	isHive               bool
	entityProperties     map[string][]entity.EntityPropertyDef
	playerPropertyValues map[string]any

	entityRenderDistances []float32

	// merge is the world the others are merged into, with -merge-dimensions.
	merge *dimensionMerge

	mapsMu        sync.Mutex
	knownMaps     map[int64]*worldstate.Map
	requestedMaps map[int64]struct{}
}

func (s *serverState) getEntityRenderDistance() float32 {
	var entityRenderDistance float32 = 0
	if len(s.entityRenderDistances) > 4 {
		var sum float32
		for _, dist := range s.entityRenderDistances {
			sum += dist
		}
		entityRenderDistance = sum / float32(len(s.entityRenderDistances))
	}
	return entityRenderDistance
}

type worldsHandler struct {
	wg      sync.WaitGroup
	ctx     context.Context
	session *proxy.Session
	mapUI   *MapUI
	log     *logrus.Entry

	scripting  *scripting.VM
	uiRecorder *uirecord.Recorder

	// lock used for when the worldState gets swapped
	worldStateMu sync.Mutex
	worldState   *worldstate.World

	serverState serverState
	settings    WorldSettings
}

type itemContainer struct {
	OpenPacket *packet.ContainerOpen
	Content    *packet.InventoryContent
}

func NewWorldsHandler(ctx context.Context, settings WorldSettings) func() *proxy.Handler {
	settings.ExcludedMobs = slices.DeleteFunc(settings.ExcludedMobs, func(mob string) bool {
		return mob == ""
	})

	if settings.ChunkRadius == 0 {
		settings.ChunkRadius = 76
	}
	if settings.Generator == "" {
		settings.Generator = worldstate.GeneratorVoid
	}

	return func() *proxy.Handler {
		w := &worldsHandler{
			ctx:      ctx,
			log:      logrus.WithField("part", "WorldsHandler"),
			settings: settings,
		}

		return &proxy.Handler{
			Name: "Worlds",

			SessionStart: w.onSessionStart,

			GameDataModifier: func(s *proxy.Session, gd *minecraft.GameData) {
				gd.ClientSideGeneration = false
			},

			OnConnect: w.onConnect,

			PacketCallback: w.packetHandler,
			OnSessionEnd: func(s *proxy.Session, wg *sync.WaitGroup) {
				wg.Add(1)
				go func() {
					defer wg.Done()
					w.SaveAndReset(true, nil)
					w.wg.Wait()
				}()
			},

			OnPlayerMove: func(s *proxy.Session) {
				playerPos := s.Player.Position
				w.currentWorld(func(world *worldstate.World) {
					world.PlayerMove(playerPos, w.serverState.getEntityRenderDistance(), 0)
					if w.serverState.merge != nil {
						world.NotePlayerPosition(playerPos)
					}
				})
			},
		}
	}
}

func (w *worldsHandler) onSessionStart(session *proxy.Session, serverName string) error {
	w.session = session
	w.serverState = serverState{
		serverName:           serverName,
		worldCounter:         0,
		openItemContainers:   make(map[byte]*itemContainer),
		dimensions:           make(map[int]protocol.DimensionDefinition),
		playerSkins:          make(map[uuid.UUID]*protocol.Skin),
		playerXUIDs:          make(map[uuid.UUID]string),
		scriptPlayerKeep:     make(map[uuid.UUID]bool),
		knownMaps:            make(map[int64]*worldstate.Map),
		requestedMaps:        make(map[int64]struct{}),
		biomes:               world.DefaultBiomes.Clone(),
		entityProperties:     make(map[string][]entity.EntityPropertyDef),
		behaviorPack:         behaviourpack.New(serverName),
		resourcePack:         resourcepack.New(),
		playerPropertyValues: make(map[string]any),
	}
	if w.settings.MergeDimensions {
		w.serverState.merge = &dimensionMerge{taken: make(map[string]bool)}
		w.log.Info(locale.Loc("worlds_merge_on", nil))
	}

	w.mapUI = NewMapUI(w)
	w.uiRecorder = nil
	if w.settings.RecordUI {
		w.uiRecorder = uirecord.New(w.entityInfo)
		w.log.Info(locale.Loc("worlds_recording_ui", nil))
	}

	w.scripting = nil
	if w.settings.Script != "" {
		w.scripting = scripting.New()
		w.scripting.GetWorld = func() *worldstate.World {
			return w.worldState // locked by calls to the vm
		}
		w.scripting.DisplayChatMessage = func(msg string) {
			w.session.SendMessage(msg)
		}
		w.scripting.SetIngameMap = func(enabled bool) {
			w.mapUI.SetEnabled(enabled)
		}
		err := w.scripting.Load(w.settings.Script)
		if err != nil {
			return err
		}
	}

	session.AddCommand(func(cmdline []string) bool {
		return w.setWorldName(strings.Join(cmdline, " "))
	}, protocol.Command{
		Name:        "setname",
		Description: locale.Loc("setname_desc", nil),
	})

	session.AddCommand(func(cmdline []string) bool {
		// void on and off; off is flat, as it always was
		gen := worldstate.GeneratorVoid
		if w.settings.Generator == worldstate.GeneratorVoid {
			gen = worldstate.GeneratorFlat
		}
		return w.setGenerator(gen)
	}, protocol.Command{
		Name:        "void",
		Description: locale.Loc("void_desc", nil),
	})

	session.AddCommand(func(args []string) bool {
		gen, err := worldstate.ParseGenerator(strings.Join(args, " "))
		if err != nil || len(args) == 0 {
			session.SendMessage(locale.Loc("generator_current", locale.Strmap{"Generator": w.settings.Generator}))
			return true
		}
		return w.setGenerator(gen)
	}, protocol.Command{
		Name:        "generator",
		Description: locale.Loc("generator_desc", nil),
	})

	session.AddCommand(func(args []string) bool {
		w.settings.ExcludedMobs = append(w.settings.ExcludedMobs, args...)
		session.SendMessage(locale.Loc("worlds_excluding", locale.Strmap{"List": strings.Join(w.settings.ExcludedMobs, ", ")}))
		return true
	}, protocol.Command{
		Name:        "exclude-mob",
		Description: locale.Loc("exclude_mob_desc", nil),
	})

	session.AddCommand(func(args []string) bool {
		w.SaveAndReset(false, nil)
		return true
	}, protocol.Command{
		Name:        "save-world",
		Description: locale.Loc("save_world_desc", nil),
	})

	// initialize a worldstate
	worldState, err := worldstate.New(w.ctx, w.serverState.dimensions, w.mapUI.SetChunk)
	if err != nil {
		return err
	}
	worldState.Generator = w.settings.Generator
	w.worldState = worldState
	return nil
}

func (w *worldsHandler) onConnect(_ *proxy.Session) bool {
	messages.SendEvent(&messages.EventSetUIState{
		State: messages.UIStateMain,
	})
	messages.SendEvent(&messages.EventSetValue{
		Name:  "worldName",
		Value: w.worldState.Name,
	})

	w.session.ClientWritePacket(&packet.ChunkRadiusUpdated{
		ChunkRadius: w.settings.ChunkRadius,
	})

	w.session.Server.WritePacket(&packet.RequestChunkRadius{
		ChunkRadius: w.settings.ChunkRadius,
	})

	mapItemID, _ := world.ItemRidByName("minecraft:filled_map")
	mapItem.Stack.ItemType.NetworkID = mapItemID

	w.session.SendMessage(locale.Loc("use_setname", nil))
	w.mapUI.Start(w.ctx)
	return false
}

func (w *worldsHandler) currentWorld(fn func(world *worldstate.World)) {
	w.worldStateMu.Lock()
	defer w.worldStateMu.Unlock() // also after a panic, or saving would hang
	fn(w.worldState)
}

// setGenerator changes the generator of the world being saved, and of the
// ones after it.
func (w *worldsHandler) setGenerator(gen worldstate.Generator) bool {
	w.currentWorld(func(world *worldstate.World) {
		world.Generator = gen
	})
	w.settings.Generator = gen
	w.session.SendMessage(generatorMessage(gen))
	return true
}

func generatorMessage(gen worldstate.Generator) string {
	switch gen {
	case worldstate.GeneratorFlat:
		return locale.Loc("generator_flat", nil)
	case worldstate.GeneratorNormal:
		return locale.Loc("generator_normal", nil)
	}
	return locale.Loc("void_generator_true", nil)
}

// setWorldName renames the world being captured. The rename can wait
// seconds for the world's resource packs to be copied into its folder (see
// worldstate.World.Rename), so it runs beside the packet loop, on the world
// that was current when the command came.
func (w *worldsHandler) setWorldName(val string) bool {
	var world *worldstate.World
	w.currentWorld(func(cur *worldstate.World) { world = cur })
	if world == nil {
		return false
	}
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		err := w.renameWorldState(world, val)
		if err != nil {
			w.log.Error(err)
			if world.Name != val {
				return
			}
		}
		w.session.SendMessage(locale.Loc("worldname_set", locale.Strmap{"Name": world.Name}))
		messages.SendEvent(&messages.EventSetValue{
			Name:  "worldName",
			Value: world.Name,
		})
	}()
	return true
}

func (w *worldsHandler) SaveAndReset(end bool, dim world.Dimension) {
	// replacing the current world state if it needs to be reset
	w.worldStateMu.Lock()
	defer w.worldStateMu.Unlock()
	if dim == nil {
		dim = w.worldState.Dimension()
	}
	if w.session.Server == nil {
		return
	}

	// if empty just reset and dont save anything
	worldState := w.worldState
	w.worldState = nil

	if len(worldState.StoredChunks) > 0 {
		// save image of the map
		if w.settings.SaveImage {
			if err := w.saveMapImage(worldState.Folder + ".png"); err != nil {
				w.log.Errorf("map image: %s", err)
			}
		}

		// reset map, increase counter for
		w.serverState.worldCounter += 1
		w.mapUI.Reset()

		if w.uiRecorder != nil {
			// this world's scoreboard, shown in its dimension of the saved world
			dimension := ""
			if m := w.serverState.merge; m != nil {
				dimension = m.scoreboardDimension(worldState.Name)
			}
			w.uiRecorder.FinishWorld(dimension)
		}
		if w.uiRecorder != nil && w.uiRecorder.HasContent() {
			w.serverState.behaviorPack.SetScript(w.uiRecorder.Script())
			w.serverState.formImages = w.uiRecorder.Images()
		}

		// taken now: the packet loop keeps changing these while it saves
		keepPlayer := w.keepPlayer()
		playerSkins := make(map[uuid.UUID]*protocol.Skin)
		maps.Copy(playerSkins, w.serverState.playerSkins)
		xuids := maps.Clone(w.serverState.playerXUIDs)
		npcPlayer := func(id uuid.UUID) bool { return isNPCPlayer(xuids, id) }

		// merged worlds are saved one after another, in order
		var prev, done chan struct{}
		if m := w.serverState.merge; m != nil {
			prev, done = m.lastSave, make(chan struct{})
			m.lastSave = done
		}

		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			if done != nil {
				defer close(done)
			}
			err := w.saveWorldState(worldState, w.session.Player, w.serverState.behaviorPack, keepPlayer, npcPlayer, playerSkins, prev)
			if err != nil {
				w.log.Error(err)
				// take it off the GUI's list of worlds being saved, or
				// the GUI shows it saving for good
				messages.SendEvent(&messages.EventProcessingWorldUpdate{
					WorldName: worldState.Name,
					State:     "",
				})
			}
		}()
	}

	if !end {
		worldState, err := worldstate.New(w.ctx, w.serverState.dimensions, w.mapUI.SetChunk)
		if err != nil {
			w.log.Error(err)
		}
		worldState.Generator = w.settings.Generator
		worldState.SetDimension(dim)
		worldState.StartPos = w.session.Player.Position
		w.worldState = worldState
		w.openWorldState()
	}
}

func (w *worldsHandler) saveWorldState(worldState *worldstate.World, player proxy.Player, behaviorPack *behaviourpack.Pack, keepPlayer, npcPlayer func(uuid.UUID) bool, playerSkins map[uuid.UUID]*protocol.Skin, prevSave <-chan struct{}) error {
	text := locale.Locm("saving_world", locale.Strmap{"Name": worldState.Name}, len(worldState.StoredChunks))
	w.log.Info(text)
	w.session.SendMessage(text)

	messages.SendEvent(&messages.EventProcessingWorldUpdate{
		WorldName: worldState.Name,
		State:     "Saving",
	})

	err := worldState.Save(
		player, w.playerData(),
		w.serverState.behaviorPack,
		w.settings.ExcludedMobs,
		worldstate.SaveOptions{
			KeepPlayer:  keepPlayer,
			NPCPlayer:   npcPlayer,
			PlayerSkins: playerSkins,
			Hive:        w.serverState.isHive,
			KnownMaps:   w.knownMapsSnapshot(),
			FormImages:  w.serverState.formImages,
		},
		w.session.Server.GameData(), w.serverState.serverName,
		w.settings.EntityCulling,
		w.serverState.getEntityRenderDistance(),
	)
	if err != nil {
		return err
	}

	if m := w.serverState.merge; m != nil {
		if prevSave != nil {
			<-prevSave
		}
		merged, err := w.mergeSavedWorld(m, worldState)
		if err != nil {
			w.log.Error(locale.Loc("worlds_merge_failed", locale.Strmap{"Name": worldState.Name, "Err": err}))
		}
		if merged {
			w.exportMapArt(worldState)
			return nil
		}
	}

	messages.SendEvent(&messages.EventProcessingWorldUpdate{
		WorldName: worldState.Name,
		State:     "Writing mcworld file",
	})

	filename := worldState.Folder + ".mcworld"
	if err := zipWorld(worldState.Folder, filename); err != nil {
		return err
	}
	w.exportMapArt(worldState)

	total, active := worldState.EntityCounts(w.serverState.getEntityRenderDistance())
	w.log.WithFields(logrus.Fields{
		"Entities": fmt.Sprintf("%d (%d)", total, active),
		"Chunks":   len(worldState.StoredChunks),
	}).Info(locale.Loc("saved", locale.Strmap{"Name": filename}))
	messages.SendEvent(&messages.EventFinishedSavingWorld{
		WorldName: worldState.Name,
		Filepath:  filename,
		Chunks:    len(worldState.StoredChunks),
		Entities:  total,
	})
	return nil
}

// zipWorld writes the world in folder to an .mcworld file.
func zipWorld(folder, filename string) error {
	f, err := os.Create(filename)
	if err != nil {
		return err
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	utils.ZipCompressPool(zw)
	if err := zw.AddFS(os.DirFS(folder)); err != nil {
		return err
	}
	return zw.Close()
}

func (w *worldsHandler) exportMapArt(worldState *worldstate.World) {
	if w.settings.MapArt {
		dir := worldState.Folder + "_mapart"
		grids, tiles, err := worldState.ExportMapArt(dir)
		if err != nil {
			w.log.Error(locale.Loc("worlds_map_art_failed", locale.Strmap{"Err": err}))
		} else if tiles > 0 {
			w.log.Info(locale.Loc("worlds_map_art_saved", locale.Strmap{"Maps": tiles, "Walls": grids, "Dir": dir}))
		}
	}
}

func (w *worldsHandler) defaultWorldName() string {
	worldName := "world"
	if w.serverState.worldCounter > 0 {
		worldName = fmt.Sprintf("world-%d", w.serverState.worldCounter)
	} else if w.serverState.worldName != "" {
		worldName = w.serverState.worldName
	}
	return worldName
}

func (w *worldsHandler) openWorldState() {
	worldName := utils.MakeValidFilename(w.defaultWorldName())
	serverName := utils.MakeValidFilename(w.serverState.serverName)
	folder := utils.PathData("worlds", serverName, worldName)

	w.worldState.BiomeRegistry = w.serverState.biomes
	w.worldState.BlockRegistry = w.serverState.blocks
	w.worldState.ResourcePacks = w.session.Server.ResourcePacks()
	w.worldState.UseHashedRids = w.serverState.useHashedRids
	w.worldState.OnMapSeen = w.onMapSeen
	w.worldState.Open(w.defaultWorldName(), folder)
}

func (w *worldsHandler) renameWorldState(world *worldstate.World, name string) error {
	worldName := utils.MakeValidFilename(name)
	serverName := utils.MakeValidFilename(w.serverState.serverName)
	folder := utils.PathData("worlds", serverName, worldName)
	return world.Rename(name, folder)
}

// entityInfo gives the recorder an entity's type and name tag.
func (w *worldsHandler) entityInfo(rid uint64) (typeID, nameTag string, ok bool) {
	w.currentWorld(func(world *worldstate.World) {
		if world == nil {
			return
		}
		world.ActEntity(rid, false, func(ent *entity.Entity) error {
			typeID, ok = ent.EntityType, true
			if name, isStr := ent.Metadata[protocol.EntityDataKeyName].(string); isStr {
				nameTag = name
			}
			return nil
		})
		// A player (Hive's NPCs are players) is saved as an entity of its
		// own type, which the saved world's menus are opened from.
		if ok && typeID == worldstate.PlayerEntityType {
			if id, found := world.PlayerUUID(rid); found {
				typeID = worldstate.PlayerEntityID(id)
			}
		}
	})
	return
}

// saveMapImage writes the in-game map of the world being saved as a PNG.
func (w *worldsHandler) saveMapImage(filename string) error {
	img := w.mapUI.ToImage()
	if img == nil {
		return fmt.Errorf("no map image for %s", filename)
	}
	// The first worlds are saved before anything else made their folder.
	if err := os.MkdirAll(filepath.Dir(filename), 0o777); err != nil {
		return err
	}
	f, err := os.Create(filename)
	if err != nil {
		return err
	}
	if err := png.Encode(f, img); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
