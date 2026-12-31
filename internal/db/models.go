// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package db

import (
	"time"

	"github.com/athNdev/carbon-panel/internal/nodestorage"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

type ServerStatus string

const (
	StatusStopped   ServerStatus = "stopped"
	StatusStarting  ServerStatus = "starting"
	StatusRunning   ServerStatus = "running"
	StatusStopping  ServerStatus = "stopping"
	StatusError     ServerStatus = "error"
	StatusUnhealthy ServerStatus = "unhealthy"
	StatusCreating  ServerStatus = "creating" // Container is being created/image pulled
	StatusPaused    ServerStatus = "paused"   // Container hibernated via cgroup freezer

	// StatusDeepSleep: container stopped via deep sleep; proxy retains route, wakes on login (MINE-121).
	StatusDeepSleep ServerStatus = "deepsleep"
)

type ModLoader string

const (
	// Vanilla
	ModLoaderVanilla ModLoader = "vanilla"

	// Forge-based
	ModLoaderForge    ModLoader = "forge"
	ModLoaderNeoForge ModLoader = "neoforge"

	// Fabric-based
	ModLoaderFabric ModLoader = "fabric"
	ModLoaderQuilt  ModLoader = "quilt"

	// Bukkit-based
	ModLoaderBukkit ModLoader = "bukkit"
	ModLoaderSpigot ModLoader = "spigot"

	// Paper-based
	ModLoaderPaper      ModLoader = "paper"
	ModLoaderPurpur     ModLoader = "purpur"
	ModLoaderPufferfish ModLoader = "pufferfish"
	ModLoaderFolia      ModLoader = "folia"

	// Hybrids (Forge + Bukkit)
	ModLoaderMagma           ModLoader = "magma"
	ModLoaderMagmaMaintained ModLoader = "magma_maintained"
	ModLoaderKetting         ModLoader = "ketting"
	ModLoaderMohist          ModLoader = "mohist"
	ModLoaderYouer           ModLoader = "youer"
	ModLoaderBanner          ModLoader = "banner"
	ModLoaderCatserver       ModLoader = "catserver"
	ModLoaderArclight        ModLoader = "arclight"

	// Sponge
	ModLoaderSpongeVanilla ModLoader = "spongevanilla"

	// Others
	ModLoaderLimbo     ModLoader = "limbo"
	ModLoaderNanoLimbo ModLoader = "nanolimbo"
	ModLoaderCrucible  ModLoader = "crucible"
	ModLoaderGlowstone ModLoader = "glowstone"
	ModLoaderCustom    ModLoader = "custom"

	// Modpack Platforms
	ModLoaderAutoCurseForge ModLoader = "auto_curseforge"
	ModLoaderCurseForge     ModLoader = "curseforge"
	ModLoaderFTBA           ModLoader = "ftba"
	ModLoaderModrinth       ModLoader = "modrinth"
)

type Server struct {
	ID          string    `json:"id" gorm:"primaryKey"`
	Name        string    `json:"name" gorm:"not null"`
	Description string    `json:"description"`
	ModLoader   ModLoader `json:"mod_loader" gorm:"not null"`
	MCVersion   string    `json:"mc_version" gorm:"not null;column:mc_version"`
	// LoaderVersion pins the exact mod loader build (e.g. "21.1.84" for
	// NeoForge). Empty means "latest for this Minecraft version", which is
	// what a server created before this field existed keeps getting.
	LoaderVersion string `json:"loader_version" gorm:"column:loader_version"`
	// ModpackLoader is the real game loader (fabric, forge, neoforge, ...)
	// underneath a modpack platform. When ModLoader is a provisioning
	// platform (modrinth, auto_curseforge), the container TYPE must stay the
	// platform so the image fetches the pack, but every display surface
	// should name the game loader players actually run. Empty means the
	// server was not created from a modpack or the loader is unknown.
	ModpackLoader ModLoader    `json:"modpack_loader" gorm:"column:modpack_loader"`
	NodeID        string       `json:"node_id" gorm:"column:node_id;default:'default'"`
	ContainerID   string       `json:"container_id" gorm:"column:container_id"`
	Status        ServerStatus `json:"status" gorm:"not null"`
	// StatusReason is the human-readable cause of the current error status
	// (e.g. a crashed game process detected in the boot log). Display
	// metadata only: empty unless Status is error.
	StatusReason    string     `json:"status_reason" gorm:"column:status_reason"`
	Port            int        `json:"port"`
	ProxyPort       int        `json:"proxy_port" gorm:"column:proxy_port"`
	ProxyHostname   string     `json:"proxy_hostname" gorm:"column:proxy_hostname;uniqueIndex:idx_proxy_hostname_listener,where:proxy_hostname != ''"`
	ProxyListenerID string     `json:"proxy_listener_id" gorm:"column:proxy_listener_id;uniqueIndex:idx_proxy_hostname_listener,where:proxy_listener_id != ''"` // Which listener this server uses
	MaxPlayers      int        `json:"max_players" gorm:"default:20;column:max_players"`
	Memory          int        `json:"memory" gorm:"default:4096"` // in MB (allocated) - IMPORTANT: This applies to the container's memory allocation first, then used to calc the JVM min/max for mc server proc inside w/ overhead
	CreatedAt       time.Time  `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt       time.Time  `json:"updated_at" gorm:"autoUpdateTime"`
	LastStarted     *time.Time `json:"last_started" gorm:"column:last_started"`
	JavaVersion     string     `json:"java_version" gorm:"column:java_version"`
	DockerImage     string     `json:"docker_image" gorm:"column:docker_image"`
	// AppliedImageID is the daemon image ID of the container that last came
	// up. A failed pull or recreate leaves the previous value in place.
	AppliedImageID string `json:"applied_image_id" gorm:"column:applied_image_id"`
	// AppliedRepoDigest is the registry digest of that image for the
	// requested repository. It is empty when the daemon has no repo digest,
	// and it is not the image config ID in AppliedImageID.
	AppliedRepoDigest string `json:"applied_repo_digest" gorm:"column:applied_repo_digest"`
	// PendingRecreationContainerID is the container that the stored settings
	// were saved to replace. The replacement is pending only while ContainerID
	// still equals it: every replacement changes ContainerID, so no writer has
	// to clear this value.
	PendingRecreationContainerID string `json:"-" gorm:"column:pending_recreation_container_id"`

	DataPath           string `json:"data_path" gorm:"not null;column:data_path"`
	Detached           bool   `json:"detached" gorm:"default:false;column:detached"`                      // Detach server container from Carbon Panel lifecycle (default: false)
	AutoStart          bool   `json:"auto_start" gorm:"default:false;column:auto_start"`                  // Start server when Carbon Panel starts (default: false)
	AutoHibernate      bool   `json:"auto_hibernate" gorm:"default:false;column:auto_hibernate"`          // Sleep/wake container on idle via cgroup freezer (MINE-18)
	IdleTimeoutMinutes int    `json:"idle_timeout_minutes" gorm:"default:10;column:idle_timeout_minutes"` // Minutes idle before auto-hibernating

	// Deep sleep: stop container on idle (zero RAM), boot on login via proxy (MINE-121).
	AutoDeepSleep           bool `json:"auto_deep_sleep" gorm:"default:false;column:auto_deep_sleep"`
	DeepSleepTimeoutMinutes int  `json:"deep_sleep_timeout_minutes" gorm:"default:30;column:deep_sleep_timeout_minutes"` // Minutes idle before deep sleep

	TPSCommand      string               `json:"tps_command" gorm:"column:tps_command"`                                     // The TPS command for this server (empty if not supported)
	AdditionalPorts []*v1.AdditionalPort `json:"additional_ports" gorm:"column:additional_ports;serializer:json"`           // Additional port configurations
	DockerOverrides *v1.DockerOverrides  `json:"docker_overrides" gorm:"column:docker_overrides;type:text;serializer:json"` // Docker container overrides

	// Runtime stats (not persisted to DB)
	MemoryUsage   float64 `json:"memory_usage" gorm:"-"`   // Current memory usage in MB
	CPUPercent    float64 `json:"cpu_percent" gorm:"-"`    // Current CPU usage percentage
	DiskUsage     int64   `json:"disk_usage" gorm:"-"`     // Total server data size in bytes
	DiskTotal     int64   `json:"disk_total" gorm:"-"`     // Total disk space available in bytes
	WorldSize     int64   `json:"world_size" gorm:"-"`     // World directory size in bytes
	PlayersOnline int     `json:"players_online" gorm:"-"` // Current players online
	TPS           float64 `json:"tps" gorm:"-"`            // Current TPS (20 is optimal)

	// SLP runtime stats (not persisted to DB)
	SLPAvailable    bool     `json:"slp_available" gorm:"-"`
	SLPLatencyMs    int64    `json:"slp_latency_ms" gorm:"-"`
	MOTD            string   `json:"motd" gorm:"-"`
	ServerVersion   string   `json:"server_version" gorm:"-"`
	ProtocolVersion int      `json:"protocol_version" gorm:"-"`
	PlayerSample    []string `json:"player_sample" gorm:"-"`
	MaxPlayersSLP   int      `json:"max_players_slp" gorm:"-"` // Actual from SLP (MaxPlayers field is config)
	Favicon         string   `json:"favicon" gorm:"-"`         // Base64 PNG from SLP

	// Join observation projection (not persisted). Distinguishes last-good
	// SLP from current playable state.
	JoinObservationKind string    `json:"join_observation_kind" gorm:"-"`
	JoinObservedAt      time.Time `json:"join_observed_at" gorm:"-"`
	LastGoodJoinAt      time.Time `json:"last_good_join_at" gorm:"-"`
}

type ServerConfig struct {
	ID        string    `json:"id" gorm:"primaryKey"`
	ServerID  string    `json:"server_id" gorm:"not null;index;column:server_id"`
	UpdatedAt time.Time `json:"updated_at" gorm:"autoUpdateTime"`
	Server    *Server   `json:"-" gorm:"foreignKey:ServerID;constraint:OnDelete:CASCADE"`

	// JVM Configuration
	UID                    *int    `json:"uid" env:"UID" default:"1000" desc:"The linux user id to run as" input:"number" label:"User ID"`
	GID                    *int    `json:"gid" env:"GID" default:"1000" desc:"The linux group id to run as" input:"number" label:"Group ID"`
	Memory                 *string `json:"memory" env:"MEMORY" default:"" desc:"Initial and maximum Java memory-heap limit" input:"text" label:"Memory" system:"true"`
	InitMemory             *string `json:"initMemory" env:"INIT_MEMORY" default:"2048M" desc:"Independently sets the initial heap size" input:"text" label:"Initial Memory" system:"true"`
	MaxMemory              *string `json:"maxMemory" env:"MAX_MEMORY" default:"3120M" desc:"Independently sets the max heap size" input:"text" label:"Maximum Memory" system:"true"`
	TZ                     *string `json:"tz" env:"TZ" default:"UTC" desc:"Timezone configuration" input:"text" label:"Timezone"`
	EnableRollingLogs      *bool   `json:"enableRollingLogs" env:"ENABLE_ROLLING_LOGS" default:"false" desc:"Enable rolling log files strategy" input:"checkbox" label:"Enable Rolling Logs"`
	EnableJMX              *bool   `json:"enableJmx" env:"ENABLE_JMX" default:"false" desc:"Enable remote JMX for profiling" input:"checkbox" label:"Enable JMX"`
	JMXHost                *string `json:"jmxHost" env:"JMX_HOST" default:"" desc:"IP/host running the Docker container for JMX" input:"text" label:"JMX Host"`
	UseAikarFlags          *bool   `json:"useAikarFlags" env:"USE_AIKAR_FLAGS" default:"false" desc:"Use Aikar's optimized JVM flags for GC tuning" input:"checkbox" label:"Use Aikar Flags"`
	UseGenerationalZgc     *bool   `json:"useGenerationalZgc" env:"USE_GENERATIONAL_ZGC" default:"false" desc:"Use Java 21+ Generational ZGC (-XX:+UseZGC -XX:+ZGenerational)" input:"checkbox" label:"Use Generational ZGC"`
	UseMeowiceFlags        *bool   `json:"useMeowiceFlags" env:"USE_MEOWICE_FLAGS" default:"false" desc:"Use MeowIce's JVM flags optimized for Java 17+" input:"checkbox" label:"Use MeowIce Flags"`
	UseMeowiceGraalVMFlags *bool   `json:"useMeowiceGraalvmFlags" env:"USE_MEOWICE_GRAALVM_FLAGS" default:"true" desc:"Enable MeowIce's flags for GraalVM" input:"checkbox" label:"Use MeowIce GraalVM Flags"`
	JVMOpts                *string `json:"jvmOpts" env:"JVM_OPTS" default:"" desc:"General JVM options" input:"text" label:"JVM Options"`
	JVMXXOpts              *string `json:"jvmXxOpts" env:"JVM_XX_OPTS" default:"" desc:"JVM -XX options" input:"text" label:"JVM XX Options"`
	JVMDDOpts              *string `json:"jvmDdOpts" env:"JVM_DD_OPTS" default:"" desc:"Comma separated list of system properties as name=value pairs" input:"text" label:"JVM DD Options"`
	ExtraArgs              *string `json:"extraArgs" env:"EXTRA_ARGS" default:"" desc:"Arguments passed to the jar file" input:"text" label:"Extra Arguments"`
	LogTimestamp           *bool   `json:"logTimestamp" env:"LOG_TIMESTAMP" default:"false" desc:"Include timestamp with each log" input:"checkbox" label:"Log Timestamp"`

	// Server Configuration
	Type                           *string `json:"type" env:"TYPE" default:"VANILLA" desc:"The server type" input:"text" label:"Server Type" system:"true"`
	CustomServer                   *string `json:"customServer" env:"CUSTOM_SERVER" default:"" desc:"URL or container path to custom server jar" input:"text" label:"Custom Server JAR"`
	CustomJarExec                  *string `json:"customJarExec" env:"CUSTOM_JAR_EXEC" default:"" desc:"Custom jar execution command (e.g. -cp classpath MainClass or -jar file.jar)" input:"text" label:"Custom JAR Execution"`
	EULA                           *string `json:"eula" env:"EULA" default:"TRUE" desc:"This MUST be set to TRUE" input:"checkbox" required:"true" label:"Accept EULA" system:"true"`
	Version                        *string `json:"version" env:"VERSION" default:"LATEST" desc:"The minecraft version" input:"text" label:"Minecraft Version" system:"true"`
	MOTD                           *string `json:"motd" env:"MOTD" default:"" desc:"Server log in message" input:"text" label:"Message of the Day"`
	Difficulty                     *string `json:"difficulty" env:"DIFFICULTY" default:"easy" desc:"Difficulty level (peaceful,easy,normal,hard)" input:"select" label:"Difficulty"`
	Icon                           *string `json:"icon" env:"ICON" default:"" desc:"URL or file path for server icon" input:"text" label:"Server Icon"`
	OverrideIcon                   *bool   `json:"overrideIcon" env:"OVERRIDE_ICON" default:"false" desc:"Override existing server icon" input:"checkbox" label:"Override Icon"`
	MaxPlayers                     *int    `json:"maxPlayers" env:"MAX_PLAYERS" default:"20" desc:"Maximum number of players" input:"number" label:"Max Players" system:"true"`
	MaxWorldSize                   *int    `json:"maxWorldSize" env:"MAX_WORLD_SIZE" default:"29999984" desc:"Maximum world size in blocks (radius)" input:"number" label:"Max World Size"`
	AllowNether                    *bool   `json:"allowNether" env:"ALLOW_NETHER" default:"true" desc:"Allow players to travel to the Nether" input:"checkbox" label:"Allow Nether"`
	AnnouncePlayerAchievements     *bool   `json:"announcePlayerAchievements" env:"ANNOUNCE_PLAYER_ACHIEVEMENTS" default:"true" desc:"Announce player achievements" input:"checkbox" label:"Announce Player Achievements"`
	EnableCommandBlock             *bool   `json:"enableCommandBlock" env:"ENABLE_COMMAND_BLOCK" default:"false" desc:"Enable command blocks" input:"checkbox" label:"Enable Command Blocks"`
	ForceGamemode                  *bool   `json:"forceGamemode" env:"FORCE_GAMEMODE" default:"false" desc:"Force players to join in default game mode" input:"checkbox" label:"Force Gamemode"`
	GenerateStructures             *bool   `json:"generateStructures" env:"GENERATE_STRUCTURES" default:"true" desc:"Generate structures like villages" input:"checkbox" label:"Generate Structures"`
	Hardcore                       *bool   `json:"hardcore" env:"HARDCORE" default:"false" desc:"Players set to spectator mode on death" input:"checkbox" label:"Hardcore Mode"`
	SnooperEnabled                 *bool   `json:"snooperEnabled" env:"SNOOPER_ENABLED" default:"false" desc:"Send data to snoop.minecraft.net" input:"checkbox" label:"Enable Snooper"`
	MaxBuildHeight                 *int    `json:"maxBuildHeight" env:"MAX_BUILD_HEIGHT" default:"256" desc:"Maximum building height" input:"number" label:"Max Build Height"`
	SpawnAnimals                   *bool   `json:"spawnAnimals" env:"SPAWN_ANIMALS" default:"true" desc:"Allow animals to spawn" input:"checkbox" label:"Spawn Animals"`
	SpawnMonsters                  *bool   `json:"spawnMonsters" env:"SPAWN_MONSTERS" default:"true" desc:"Allow monsters to spawn" input:"checkbox" label:"Spawn Monsters"`
	SpawnNPCs                      *bool   `json:"spawnNpcs" env:"SPAWN_NPCS" default:"true" desc:"Allow villagers to spawn" input:"checkbox" label:"Spawn NPCs"`
	SpawnProtection                *int    `json:"spawnProtection" env:"SPAWN_PROTECTION" default:"16" desc:"Area that non-ops cannot edit (0 to disable)" input:"number" label:"Spawn Protection"`
	ViewDistance                   *int    `json:"viewDistance" env:"VIEW_DISTANCE" default:"10" desc:"Server-side viewing distance in chunks" input:"number" label:"View Distance"`
	Seed                           *string `json:"seed" env:"SEED" default:"" desc:"World generation seed" input:"text" label:"World Seed"`
	Mode                           *string `json:"mode" env:"MODE" default:"survival" desc:"Game mode (creative,survival,adventure,spectator)" input:"select" label:"Game Mode"`
	PVP                            *bool   `json:"pvp" env:"PVP" default:"true" desc:"Enable player-vs-player mode" input:"checkbox" label:"Enable PVP"`
	LevelType                      *string `json:"levelType" env:"LEVEL_TYPE" default:"minecraft:default" desc:"World generation type" input:"text" label:"Level Type"`
	GeneratorSettings              *string `json:"generatorSettings" env:"GENERATOR_SETTINGS" default:"" desc:"Additional world generation settings" input:"text" label:"Generator Settings"`
	Level                          *string `json:"level" env:"LEVEL" default:"world" desc:"World save name" input:"text" label:"World Name"`
	OnlineMode                     *bool   `json:"onlineMode" env:"ONLINE_MODE" default:"true" desc:"Authenticate players against Minecraft account database" input:"checkbox" label:"Online Mode"`
	AllowFlight                    *bool   `json:"allowFlight" env:"ALLOW_FLIGHT" default:"false" desc:"Allow flight in survival mode with mods" input:"checkbox" label:"Allow Flight"`
	ServerName                     *string `json:"serverName" env:"SERVER_NAME" default:"" desc:"The server name" input:"text" label:"Server Name"`
	ServerPort                     *int    `json:"serverPort" env:"SERVER_PORT" default:"25565" desc:"Server port (only change if using host networking)" input:"number" label:"Server Port" system:"true"`
	PlayerIdleTimeout              *int    `json:"playerIdleTimeout" env:"PLAYER_IDLE_TIMEOUT" default:"0" desc:"Player idle timeout" input:"number" label:"Player Idle Timeout"`
	SyncChunkWrites                *bool   `json:"syncChunkWrites" env:"SYNC_CHUNK_WRITES" default:"true" desc:"Sync chunk writes" input:"checkbox" label:"Sync Chunk Writes"`
	EnableStatus                   *bool   `json:"enableStatus" env:"ENABLE_STATUS" default:"true" desc:"Enable server status" input:"checkbox" label:"Enable Status"`
	EntityBroadcastRangePercentage *int    `json:"entityBroadcastRangePercentage" env:"ENTITY_BROADCAST_RANGE_PERCENTAGE" default:"100" desc:"Entity broadcast range percentage" input:"number" label:"Entity Broadcast Range Percentage"`
	FunctionPermissionLevel        *int    `json:"functionPermissionLevel" env:"FUNCTION_PERMISSION_LEVEL" default:"2" desc:"Function permission level" input:"number" label:"Function Permission Level"`
	NetworkCompressionThreshold    *int    `json:"networkCompressionThreshold" env:"NETWORK_COMPRESSION_THRESHOLD" default:"256" desc:"Network compression threshold" input:"number" label:"Network Compression Threshold"`
	OpPermissionLevel              *int    `json:"opPermissionLevel" env:"OP_PERMISSION_LEVEL" default:"4" desc:"OP permission level" input:"number" label:"OP Permission Level"`
	PreventProxyConnections        *bool   `json:"preventProxyConnections" env:"PREVENT_PROXY_CONNECTIONS" default:"false" desc:"Prevent proxy connections" input:"checkbox" label:"Prevent Proxy Connections"`
	UseNativeTransport             *bool   `json:"useNativeTransport" env:"USE_NATIVE_TRANSPORT" default:"true" desc:"Use native transport" input:"checkbox" label:"Use Native Transport"`
	SimulationDistance             *int    `json:"simulationDistance" env:"SIMULATION_DISTANCE" default:"10" desc:"Simulation distance" input:"number" label:"Simulation Distance"`
	EnableQuery                    *bool   `json:"enableQuery" env:"ENABLE_QUERY" default:"false" desc:"Enable GameSpy query protocol" input:"checkbox" label:"Enable Query"`
	QueryPort                      *int    `json:"queryPort" env:"QUERY_PORT" default:"25565" desc:"UDP port for GameSpy query" input:"number" label:"Query Port"`
	ServerPropertiesEscapeUnicode  *bool   `json:"serverPropertiesEscapeUnicode" env:"SERVER_PROPERTIES_ESCAPE_UNICODE" default:"false" desc:"Escape unicode in server.properties (-1.20 compatibility)" input:"checkbox" label:"Escape Unicode in Server Properties"`
	AcceptsTransfers               *bool   `json:"acceptsTransfers" env:"ACCEPTS_TRANSFERS" default:"false" desc:"Allow player transfers between servers" input:"checkbox" label:"Accepts Transfers"`
	BroadcastConsoleToOps          *bool   `json:"broadcastConsoleToOps" env:"BROADCAST_CONSOLE_TO_OPS" default:"true" desc:"Broadcast console messages to ops" input:"checkbox" label:"Broadcast Console to OPs"`
	BugReportLink                  *string `json:"bugReportLink" env:"BUG_REPORT_LINK" default:"" desc:"Custom bug report URL" input:"text" label:"Bug Report Link"`
	EnforceSecureProfile           *bool   `json:"enforceSecureProfile" env:"ENFORCE_SECURE_PROFILE" default:"true" desc:"Require secure chat/profile" input:"checkbox" label:"Enforce Secure Profile"`
	HideOnlinePlayers              *bool   `json:"hideOnlinePlayers" env:"HIDE_ONLINE_PLAYERS" default:"false" desc:"Hide online players from the server list" input:"checkbox" label:"Hide Online Players"`
	LogIPs                         *bool   `json:"logIps" env:"LOG_IPS" default:"true" desc:"Log connecting player IPs" input:"checkbox" label:"Log Player IPs"`
	MaxChainedNeighborUpdates      *int    `json:"maxChainedNeighborUpdates" env:"MAX_CHAINED_NEIGHBOR_UPDATES" default:"1000000" desc:"Maximum chained neighbor updates" input:"number" label:"Max Chained Neighbor Updates"`
	PauseWhenEmptySeconds          *int    `json:"pauseWhenEmptySeconds" env:"PAUSE_WHEN_EMPTY_SECONDS" default:"60" desc:"Pause ticking when server empty N seconds (0 disables, MINE-119 sleep baseline)" input:"number" label:"Pause When Empty"`
	RateLimit                      *int    `json:"rateLimit" env:"RATE_LIMIT" default:"0" desc:"Rate limit in packets per second" input:"number" label:"Rate Limit"`
	RegionFileCompression          *string `json:"regionFileCompression" env:"REGION_FILE_COMPRESSION" default:"deflate" desc:"Compression type for region files" input:"text" label:"Region File Compression"`
	ResourcePackID                 *string `json:"resourcePackId" env:"RESOURCE_PACK_ID" default:"" desc:"Custom resource pack ID" input:"text" label:"Resource Pack ID"`
	ResourcePackPrompt             *string `json:"resourcePackPrompt" env:"RESOURCE_PACK_PROMPT" default:"" desc:"Prompt shown when resource pack offered" input:"text" label:"Resource Pack Prompt"`
	StatusHeartbeatInterval        *int    `json:"statusHeartbeatInterval" env:"STATUS_HEARTBEAT_INTERVAL" default:"0" desc:"Status heartbeat interval (ms)" input:"number" label:"Status Heartbeat Interval"`
	ExecDirectly                   *bool   `json:"execDirectly" env:"EXEC_DIRECTLY" default:"false" desc:"Enable docker attach with color and interactive capabilities" input:"checkbox" label:"Execute Directly"`
	StopServerAnnounceDelay        *int    `json:"stopServerAnnounceDelay" env:"STOP_SERVER_ANNOUNCE_DELAY" default:"0" desc:"Delay in seconds after shutdown announcement" input:"number" label:"Stop Server Announce Delay"`
	Proxy                          *string `json:"proxy" env:"PROXY" default:"" desc:"HTTP/HTTPS proxy URL" input:"text" label:"Proxy URL"`
	Console                        *bool   `json:"console" env:"CONSOLE" default:"true" desc:"Console setting for older Spigot versions" input:"checkbox" label:"Enable Console"`
	GUI                            *bool   `json:"gui" env:"GUI" default:"true" desc:"GUI interface setting for older servers" input:"checkbox" label:"Enable GUI"`
	StopDuration                   *int    `json:"stopDuration" env:"STOP_DURATION" default:"60" desc:"Seconds to wait for graceful shutdown" input:"number" label:"Stop Duration"`
	SetupOnly                      *bool   `json:"setupOnly" env:"SETUP_ONLY" default:"false" desc:"Setup server files without launching" input:"checkbox" label:"Setup Only"`
	UseFlareFlags                  *bool   `json:"useFlareFlags" env:"USE_FLARE_FLAGS" default:"false" desc:"Enable JVM flags for Flare profiling suite" input:"checkbox" label:"Use Flare Flags"`
	UseSimdFlags                   *bool   `json:"useSimdFlags" env:"USE_SIMD_FLAGS" default:"false" desc:"Support for optimized SIMD operations" input:"checkbox" label:"Use SIMD Flags"`
	CustomServerProperties         *string `json:"customServerProperties" env:"CUSTOM_SERVER_PROPERTIES" default:"" desc:"Extra newline delimited name=value pairs to be added to \"server.properties\"" input:"text" label:"Custom Server Properties"`

	// Custom Resource Pack
	ResourcePack        *string `json:"resourcePack" env:"RESOURCE_PACK" default:"" desc:"Link to custom resource pack" input:"text" label:"Resource Pack URL"`
	ResourcePackSHA1    *string `json:"resourcePackSha1" env:"RESOURCE_PACK_SHA1" default:"" desc:"Checksum for custom resource pack" input:"text" label:"Resource Pack SHA1"`
	ResourcePackEnforce *bool   `json:"resourcePackEnforce" env:"RESOURCE_PACK_ENFORCE" default:"false" desc:"Enforce resource pack on clients" input:"checkbox" label:"Enforce Resource Pack"`

	// Management Server passthrough for the itzg image env (MINE-127):
	// becoming the management server ourselves is aspirational and out of
	// scope — these fields must stay so existing configs keep working.
	ManagementServerAllowedOrigins      *string `json:"managementServerAllowedOrigins" env:"MANAGEMENT_SERVER_ALLOWED_ORIGINS" default:"" desc:"Allowed CORS origins for management server" input:"text" label:"Management Server Allowed Origins"`
	ManagementServerEnabled             *bool   `json:"managementServerEnabled" env:"MANAGEMENT_SERVER_ENABLED" default:"false" desc:"Enable management server interface" input:"checkbox" label:"Enable Management Server"`
	ManagementServerHost                *string `json:"managementServerHost" env:"MANAGEMENT_SERVER_HOST" default:"0.0.0.0" desc:"Host address for management server" input:"text" label:"Management Server Host"`
	ManagementServerPort                *int    `json:"managementServerPort" env:"MANAGEMENT_SERVER_PORT" default:"0" desc:"Port for management server" input:"number" label:"Management Server Port"`
	ManagementServerSecret              *string `json:"managementServerSecret" env:"MANAGEMENT_SERVER_SECRET" default:"" desc:"Shared secret for management server authentication" input:"password" label:"Management Server Secret"`
	ManagementServerTLSEnabled          *bool   `json:"managementServerTlsEnabled" env:"MANAGEMENT_SERVER_TLS_ENABLED" default:"false" desc:"Enable TLS for management server" input:"checkbox" label:"Management Server TLS Enabled"`
	ManagementServerTLSKeystore         *string `json:"managementServerTlsKeystore" env:"MANAGEMENT_SERVER_TLS_KEYSTORE" default:"" desc:"Path to TLS keystore" input:"text" label:"Management Server TLS Keystore"`
	ManagementServerTLSKeystorePassword *string `json:"managementServerTlsKeystorePassword" env:"MANAGEMENT_SERVER_TLS_KEYSTORE_PASSWORD" default:"" desc:"Password for TLS keystore" input:"password" label:"Management Server TLS Keystore Password"`

	// Ops / Admins
	UserAPIProvider *string `json:"userApiProvider" env:"USER_API_PROVIDER" default:"playerdb" desc:"Username resolution provider (playerdb,mojang)" input:"select" label:"User API Provider"`
	Ops             *string `json:"ops" env:"OPS" default:"" desc:"Comma-separated list of operator usernames/UUIDs" input:"text" label:"Operators"`
	OpsFile         *string `json:"opsFile" env:"OPS_FILE" default:"" desc:"Path or URL to ops file" input:"text" label:"Ops File"`
	ExistingOpsFile *string `json:"existingOpsFile" env:"EXISTING_OPS_FILE" default:"SYNC_FILE_MERGE_LIST" desc:"Behavior when ops file exists (SKIP,SYNCHRONIZE,MERGE,SYNC_FILE_MERGE_LIST)" input:"select" label:"Existing Ops File Behavior"`

	// Whitelist
	EnableWhitelist       *bool   `json:"enableWhitelist" env:"ENABLE_WHITELIST" default:"false" desc:"Enable server whitelist" input:"checkbox" label:"Enable Whitelist"`
	Whitelist             *string `json:"whitelist" env:"WHITELIST" default:"" desc:"Comma-separated list of usernames/UUIDs" input:"text" label:"Whitelist Players"`
	WhitelistFile         *string `json:"whitelistFile" env:"WHITELIST_FILE" default:"" desc:"URL or path to whitelist JSON file" input:"text" label:"Whitelist File"`
	OverrideWhitelist     *bool   `json:"overrideWhitelist" env:"OVERRIDE_WHITELIST" default:"false" desc:"Regenerate whitelist on each startup" input:"checkbox" label:"Override Whitelist"`
	ExistingWhitelistFile *string `json:"existingWhitelistFile" env:"EXISTING_WHITELIST_FILE" default:"SYNC_FILE_MERGE_LIST" desc:"Behavior when whitelist file exists (SKIP,SYNCHRONIZE,MERGE,SYNC_FILE_MERGE_LIST)" input:"select" label:"Existing Whitelist File Behavior"`
	EnforceWhitelist      *bool   `json:"enforceWhitelist" env:"ENFORCE_WHITELIST" default:"false" desc:"Enforce whitelist changes immediately" input:"checkbox" label:"Enforce Whitelist"`

	// RCON
	EnableRCON             *bool   `json:"enableRcon" env:"ENABLE_RCON" default:"true" desc:"Enable RCON support" input:"checkbox" label:"Enable RCON"`
	RCONPassword           *string `json:"rconPassword" env:"RCON_PASSWORD" default:"" desc:"RCON password (MUST be changed)" input:"password" required:"true" label:"RCON Password"`
	RCONPort               *int    `json:"rconPort" env:"RCON_PORT" default:"25575" desc:"RCON port" input:"number" label:"RCON Port"`
	BroadcastRCONToOps     *bool   `json:"broadcastRconToOps" env:"BROADCAST_RCON_TO_OPS" default:"false" desc:"Broadcast RCON to ops" input:"checkbox" label:"Broadcast RCON to OPs"`
	RCONCmdsStartup        *string `json:"rconCmdsStartup" env:"RCON_CMDS_STARTUP" default:"" desc:"RCON commands to execute on server start" input:"text" label:"RCON Commands on Startup"`
	RCONCmdsOnConnect      *string `json:"rconCmdsOnConnect" env:"RCON_CMDS_ON_CONNECT" default:"" desc:"RCON commands to execute on client connect" input:"text" label:"RCON Commands on Connect"`
	RCONCmdsFirstConnect   *string `json:"rconCmdsFirstConnect" env:"RCON_CMDS_FIRST_CONNECT" default:"" desc:"RCON commands to execute on first client connect" input:"text" label:"RCON Commands on First Connect"`
	RCONCmdsOnDisconnect   *string `json:"rconCmdsOnDisconnect" env:"RCON_CMDS_ON_DISCONNECT" default:"" desc:"RCON commands to execute on client disconnect" input:"text" label:"RCON Commands on Disconnect"`
	RCONCmdsLastDisconnect *string `json:"rconCmdsLastDisconnect" env:"RCON_CMDS_LAST_DISCONNECT" default:"" desc:"RCON commands to execute on last client disconnect" input:"text" label:"RCON Commands on Last Disconnect"`

	// Forge Configuration
	ForgeVersion      *string `json:"forgeVersion" env:"FORGE_VERSION" default:"" desc:"Specific Forge version to install" input:"text" label:"Forge Version"`
	ForgeInstaller    *string `json:"forgeInstaller" env:"FORGE_INSTALLER" default:"" desc:"Path to pre-downloaded Forge installer" input:"text" label:"Forge Installer"`
	ForgeInstallerURL *string `json:"forgeInstallerUrl" env:"FORGE_INSTALLER_URL" default:"" desc:"URL to download Forge installer" input:"text" label:"Forge Installer URL"`

	// CurseForge
	CFAPIKey                  *string `json:"cfApiKey" env:"CF_API_KEY" default:"" desc:"Optional CurseForge API Key. Inherits from Global Settings if empty, or uses keyless container fallback." input:"password" label:"CurseForge API Key"`
	CFAPIKeyFile              *string `json:"cfApiKeyFile" env:"CF_API_KEY_FILE" default:"" desc:"Path to file containing CurseForge API Key" input:"text" label:"CurseForge API Key File"`
	CFPageURL                 *string `json:"cfPageUrl" env:"CF_PAGE_URL" default:"" desc:"CurseForge modpack or file URL (e.g. https://www.curseforge.com/minecraft/modpacks/all-the-mods-9). Slug and File ID are assumed automatically." input:"text" label:"CurseForge Page URL"`
	CFSlug                    *string `json:"cfSlug" env:"CF_SLUG" default:"" desc:"CurseForge modpack slug (auto-assumed from URL or server name)" input:"text" label:"CurseForge Slug"`
	CFFileID                  *string `json:"cfFileId" env:"CF_FILE_ID" default:"" desc:"CurseForge numeric file ID (auto-extracted from URL if /files/... is present)" input:"text" label:"CurseForge File ID"`
	CFModpackZip              *string `json:"cfModpackZip" env:"CF_MODPACK_ZIP" default:"" desc:"Container path to unpublished modpack zip" input:"text" label:"CurseForge Modpack Zip"`
	CFFilenameMatcher         *string `json:"cfFilenameMatcher" env:"CF_FILENAME_MATCHER" default:"" desc:"Substring to match desired filename" input:"text" label:"CurseForge Filename Matcher"`
	CFExcludeIncludeFile      *string `json:"cfExcludeIncludeFile" env:"CF_EXCLUDE_INCLUDE_FILE" default:"" desc:"JSON file for global/modpack exclusions" input:"text" label:"CurseForge Exclude/Include File"`
	CFExcludeMods             *string `json:"cfExcludeMods" env:"CF_EXCLUDE_MODS" default:"" desc:"Comma/space delimited list of mod slugs/IDs to exclude" input:"text" label:"CurseForge Exclude Mods"`
	CFForceIncludeMods        *string `json:"cfForceIncludeMods" env:"CF_FORCE_INCLUDE_MODS" default:"" desc:"Comma/space delimited list of mod slugs/IDs to include" input:"text" label:"CurseForge Force Include Mods"`
	CFForceSynchronize        *bool   `json:"cfForceSynchronize" env:"CF_FORCE_SYNCHRONIZE" default:"false" desc:"Re-sync and update modpack files on server startup" input:"checkbox" label:"CurseForge Force Synchronize"`
	CFSetLevelFrom            *string `json:"cfSetLevelFrom" env:"CF_SET_LEVEL_FROM" default:"" desc:"Set LEVEL from WORLD_FILE or OVERRIDES" input:"select" label:"CurseForge Set Level From"`
	CFParallelDownloads       *int    `json:"cfParallelDownloads" env:"CF_PARALLEL_DOWNLOADS" default:"4" desc:"Number of concurrent mod downloads (default: 4)" input:"number" label:"CurseForge Parallel Downloads"`
	CFOverridesSkipExisting   *bool   `json:"cfOverridesSkipExisting" env:"CF_OVERRIDES_SKIP_EXISTING" default:"false" desc:"Skip existing files in overrides" input:"checkbox" label:"CurseForge Skip Existing Overrides"`
	CFForceReinstallModloader *bool   `json:"cfForceReinstallModloader" env:"CF_FORCE_REINSTALL_MODLOADER" default:"false" desc:"Force reinstall modloader (cleared after start)" input:"checkbox" label:"Force Reinstall Modloader" ephemeral:"true"`

	// Modrinth
	ModrinthModpack                    *string `json:"modrinthModpack" env:"MODRINTH_MODPACK" default:"" desc:"Modrinth modpack project slug, ID, URL, or local mrpack file path" input:"text" label:"Modrinth Modpack"`
	ModrinthModpackVersionType         *string `json:"modrinthModpackVersionType" env:"MODRINTH_MODPACK_VERSION_TYPE" default:"release" desc:"Version type for modpack (release, beta, alpha)" input:"select" label:"Modrinth Modpack Version Type"`
	ModrinthVersion                    *string `json:"modrinthVersion" env:"MODRINTH_VERSION" default:"" desc:"Specific version ID or number from the Metadata section" input:"text" label:"Modrinth Version"`
	ModrinthLoader                     *string `json:"modrinthLoader" env:"MODRINTH_LOADER" default:"" desc:"Mod loader for narrowing versions (forge, fabric, quilt)" input:"select" label:"Modrinth Loader"`
	ModrinthIgnoreMissingFiles         *string `json:"modrinthIgnoreMissingFiles" env:"MODRINTH_IGNORE_MISSING_FILES" default:"" desc:"Comma or newline delimited list of files to ignore if missing" input:"text" label:"Ignore Missing Files"`
	ModrinthExcludeFiles               *string `json:"modrinthExcludeFiles" env:"MODRINTH_EXCLUDE_FILES" default:"" desc:"Comma or newline delimited list of partial file names to exclude" input:"text" label:"Exclude Files"`
	ModrinthForceIncludeFiles          *string `json:"modrinthForceIncludeFiles" env:"MODRINTH_FORCE_INCLUDE_FILES" default:"" desc:"Comma or newline delimited list of partial file names to force include" input:"text" label:"Force Include Files"`
	ModrinthForceSynchronize           *bool   `json:"modrinthForceSynchronize" env:"MODRINTH_FORCE_SYNCHRONIZE" default:"false" desc:"Force re-evaluation of excludes/includes" input:"checkbox" label:"Force Synchronize"`
	ModrinthDefaultExcludeIncludes     *string `json:"modrinthDefaultExcludeIncludes" env:"MODRINTH_DEFAULT_EXCLUDE_INCLUDES" default:"" desc:"Set to empty string to disable default exclude/includes" input:"text" label:"Default Exclude/Includes"`
	ModrinthOverridesExclusions        *string `json:"modrinthOverridesExclusions" env:"MODRINTH_OVERRIDES_EXCLUSIONS" default:"" desc:"Comma or newline delimited list of ant-style paths to exclude from overrides" input:"text" label:"Overrides Exclusions"`
	ModrinthProjects                   *string `json:"modrinthProjects" env:"MODRINTH_PROJECTS" default:"" desc:"Comma, newline, or @file list of Modrinth project slugs or IDs" input:"text" label:"Modrinth Projects"`
	ModrinthDownloadDependencies       *string `json:"modrinthDownloadDependencies" env:"MODRINTH_DOWNLOAD_DEPENDENCIES" default:"none" desc:"Dependency download mode (none, required, optional)" input:"select" label:"Modrinth Download Dependencies"`
	ModrinthProjectsDefaultVersionType *string `json:"modrinthProjectsDefaultVersionType" env:"MODRINTH_PROJECTS_DEFAULT_VERSION_TYPE" default:"release" desc:"Default version type to select (release, beta, alpha)" input:"select" label:"Modrinth Default Version Type"`
	VersionFromModrinthProjects        *bool   `json:"versionFromModrinthProjects" env:"VERSION_FROM_MODRINTH_PROJECTS" default:"false" desc:"Automatically set VERSION from Modrinth project compatibility" input:"checkbox" label:"Version From Modrinth Projects"`
	ModrinthToken                      *string `json:"modrinthToken" env:"MODRINTH_TOKEN" default:"" desc:"Modrinth Personal Access Token (PAT) for increased rate limits" input:"password" label:"Modrinth Token"`
	ModrinthUserAgent                  *string `json:"modrinthUserAgent" env:"MODRINTH_USER_AGENT" default:"" desc:"Custom User-Agent header for Modrinth API requests" input:"text" label:"Modrinth User-Agent"`
	PackwizURL                         *string `json:"packwizUrl" env:"PACKWIZ_URL" default:"" desc:"URL to pack.toml for Packwiz modpack bootstrapping" input:"text" label:"Packwiz URL"`
}

type Mod struct {
	ID          string    `json:"id" gorm:"primaryKey"`
	ServerID    string    `json:"server_id" gorm:"not null;index;column:server_id"`
	Name        string    `json:"name" gorm:"not null"`
	FileName    string    `json:"file_name" gorm:"not null;column:file_name"`
	Version     string    `json:"version"`
	ModID       string    `json:"mod_id" gorm:"column:mod_id"`
	Description string    `json:"description"`
	Enabled     bool      `json:"enabled" gorm:"default:true"`
	UploadedAt  time.Time `json:"uploaded_at" gorm:"autoCreateTime;column:uploaded_at"`
	FileSize    int64     `json:"file_size" gorm:"column:file_size"`
	Server      *Server   `json:"-" gorm:"foreignKey:ServerID;constraint:OnDelete:CASCADE"`
}

type IndexedModpack struct {
	ServerSide    string    `json:"server_side"`                               // Project-level server support declared by the indexer.
	ID            string    `json:"id" gorm:"primaryKey"`                      // Format: "indexer-originalId"
	IndexerID     string    `json:"indexer_id" gorm:"index;column:indexer_id"` // Original ID from indexer
	Indexer       string    `json:"indexer" gorm:"index"`                      // "fuego", "modrinth", etc.
	Name          string    `json:"name" gorm:"not null;index"`
	Slug          string    `json:"slug" gorm:"index"`
	Summary       string    `json:"summary"`
	Description   string    `json:"description" gorm:"type:text"`
	LogoURL       string    `json:"logo_url" gorm:"column:logo_url"`
	WebsiteURL    string    `json:"website_url" gorm:"column:website_url"`
	DownloadCount int64     `json:"download_count" gorm:"column:download_count"`
	Categories    string    `json:"categories"`    // JSON array stored as string
	GameVersions  string    `json:"game_versions"` // JSON array stored as string
	ModLoaders    string    `json:"mod_loaders"`   // JSON array stored as string
	LatestFileID  string    `json:"latest_file_id" gorm:"column:latest_file_id"`
	DateCreated   time.Time `json:"date_created" gorm:"column:date_created"`
	DateModified  time.Time `json:"date_modified" gorm:"column:date_modified"`
	DateReleased  time.Time `json:"date_released" gorm:"column:date_released"`
	UpdatedAt     time.Time `json:"updated_at" gorm:"autoUpdateTime"`
	IndexedAt     time.Time `json:"indexed_at" gorm:"autoCreateTime"`
	// Computed fields for server creation
	MCVersion      string `json:"mc_version" gorm:"column:mc_version"`           // Primary MC version
	JavaVersion    string `json:"java_version" gorm:"column:java_version"`       // Required Java version
	DockerImage    string `json:"docker_image" gorm:"column:docker_image"`       // Recommended Docker image
	RecommendedRAM int    `json:"recommended_ram" gorm:"column:recommended_ram"` // Recommended RAM in MB
	IndexError     string `json:"index_error" gorm:"column:index_error"`         // Last indexer/sync error (MOD-2)
}

type IndexedModpackFile struct {
	ID               string          `json:"id" gorm:"primaryKey"`
	ModpackID        string          `json:"modpack_id" gorm:"index;column:modpack_id"`
	DisplayName      string          `json:"display_name" gorm:"column:display_name"`
	FileName         string          `json:"file_name" gorm:"column:file_name"`
	FileDate         time.Time       `json:"file_date" gorm:"column:file_date"`
	FileLength       int64           `json:"file_length" gorm:"column:file_length"`
	ReleaseType      string          `json:"release_type" gorm:"column:release_type"` // "release", "beta", "alpha"
	DownloadURL      string          `json:"download_url" gorm:"column:download_url"`
	GameVersions     string          `json:"game_versions"` // JSON array stored as string
	ModLoader        string          `json:"mod_loader" gorm:"column:mod_loader"`
	ServerPackFileID *string         `json:"server_pack_file_id" gorm:"column:server_pack_file_id"`
	Sha256           string          `json:"sha256" gorm:"column:sha256"` // SHA256 checksum (MOD-4)
	Modpack          *IndexedModpack `json:"-" gorm:"foreignKey:ModpackID;constraint:OnDelete:CASCADE"`
}

type ModpackFavorite struct {
	ID        string          `json:"id" gorm:"primaryKey"`
	ModpackID string          `json:"modpack_id" gorm:"index;column:modpack_id"`
	CreatedAt time.Time       `json:"created_at" gorm:"autoCreateTime"`
	Modpack   *IndexedModpack `json:"modpack,omitempty" gorm:"foreignKey:ModpackID;constraint:OnDelete:CASCADE"`
}

// ProxyConfig stores the global proxy configuration
type ProxyConfig struct {
	ID        string    `json:"id" gorm:"primaryKey"`
	Enabled   bool      `json:"enabled" gorm:"not null;default:false"`
	BaseURL   string    `json:"base_url" gorm:"column:base_url"`
	UpdatedAt time.Time `json:"updated_at" gorm:"autoUpdateTime"`
}

// ProxyListener represents an individual proxy listening port configuration
type ProxyListener struct {
	ID            string    `json:"id" gorm:"primaryKey"`
	Port          int       `json:"port" gorm:"not null;uniqueIndex"`
	Name          string    `json:"name"` // e.g., "Primary", "Secondary", "Development"
	Description   string    `json:"description"`
	Enabled       bool      `json:"enabled" gorm:"not null;default:true"`
	IsDefault     bool      `json:"is_default" gorm:"not null;default:false"`
	ProxyProtocol bool      `json:"proxy_protocol" gorm:"not null;default:false"`
	CreatedAt     time.Time `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt     time.Time `json:"updated_at" gorm:"autoUpdateTime"`
}

// RegistrationInvite represents a shareable invite link for controlled registration
type RegistrationInvite struct {
	ID          string     `json:"id" gorm:"primaryKey"`
	Code        string     `json:"code" gorm:"not null;uniqueIndex"`
	Description string     `json:"description"`
	Roles       []string   `json:"roles" gorm:"column:roles;serializer:json"`
	PinHash     string     `json:"-" gorm:"column:pin_hash"`
	MaxUses     int        `json:"max_uses" gorm:"default:0;column:max_uses"`
	UseCount    int        `json:"use_count" gorm:"default:0;column:use_count"`
	ExpiresAt   *time.Time `json:"expires_at" gorm:"column:expires_at"`
	CreatedBy   string     `json:"created_by" gorm:"not null;column:created_by"`
	CreatedAt   time.Time  `json:"created_at" gorm:"autoCreateTime"`
}

// User represents a user account
type User struct {
	ID           string     `json:"id" gorm:"primaryKey"`
	Username     string     `json:"username" gorm:"not null;uniqueIndex:idx_user_provider"`
	Email        *string    `json:"email" gorm:"index"`
	PasswordHash string     `json:"-" gorm:"column:password_hash"`
	AuthProvider string     `json:"auth_provider" gorm:"not null;default:'local';uniqueIndex:idx_user_provider"`
	OIDCSubject  string     `json:"oidc_subject" gorm:"column:oidc_subject;uniqueIndex:idx_oidc_identity,where:oidc_subject != ''"`
	OIDCIssuer   string     `json:"oidc_issuer" gorm:"column:oidc_issuer;uniqueIndex:idx_oidc_identity,where:oidc_subject != ''"`
	IsActive     bool       `json:"is_active" gorm:"not null;default:true"`
	LastLogin    *time.Time `json:"last_login" gorm:"column:last_login"`
	CreatedAt    time.Time  `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt    time.Time  `json:"updated_at" gorm:"autoUpdateTime"`
}

// Role represents a role in the RBAC system
type Role struct {
	ID          string    `json:"id" gorm:"primaryKey"`
	Name        string    `json:"name" gorm:"not null;uniqueIndex"`
	Description string    `json:"description"`
	IsSystem    bool      `json:"is_system" gorm:"not null;default:false"`
	IsDefault   bool      `json:"is_default" gorm:"not null;default:false"`
	CreatedAt   time.Time `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt   time.Time `json:"updated_at" gorm:"autoUpdateTime"`
}

// UserRole records a role grant from a specific source.
type UserRole struct {
	ID        string    `json:"id" gorm:"primaryKey"`
	UserID    string    `json:"user_id" gorm:"not null;index;column:user_id;index:idx_user_role_source,priority:1"`
	RoleName  string    `json:"role_name" gorm:"not null;index;column:role_name;index:idx_user_role_source,priority:3"`
	Source    string    `json:"source" gorm:"not null;default:'local';index:idx_user_role_source,priority:2"`
	CreatedAt time.Time `json:"created_at" gorm:"autoCreateTime"`
}

// SystemSetting stores key-value pairs for internal system configuration.
type SystemSetting struct {
	Key   string `gorm:"primaryKey"`
	Value string `gorm:"not null"`
}

// APIToken represents a long-lived API token for programmatic access
type APIToken struct {
	ID            string     `json:"id" gorm:"primaryKey"`
	UserID        string     `json:"user_id" gorm:"not null;index;column:user_id"`
	Name          string     `json:"name" gorm:"not null"`
	TokenHash     string     `json:"-" gorm:"not null;uniqueIndex;column:token_hash"`
	ExpiresAt     *time.Time `json:"expires_at" gorm:"column:expires_at"`
	LastUsedAt    *time.Time `json:"last_used_at" gorm:"column:last_used_at"`
	IsModuleToken bool       `json:"is_module_token" gorm:"default:false;column:is_module_token"`
	CreatedAt     time.Time  `json:"created_at" gorm:"autoCreateTime"`
	User          *User      `json:"-" gorm:"foreignKey:UserID;constraint:OnDelete:CASCADE"`
}

// UserTOTP is a local account's authenticator-app (TOTP) second factor. A row
// whose ConfirmedAt is nil is an enrollment the user has not yet proven with a
// code; it never challenges sign-in. LastUsedStep is the newest 30-second
// time step accepted for this account, so a code cannot be replayed.
// FactorID is new for every enrollment, so a write checked against one factor
// cannot apply to a factor that replaced it.
type UserTOTP struct {
	UserID              string     `json:"user_id" gorm:"primaryKey;column:user_id"`
	FactorID            string     `json:"-" gorm:"not null;default:'';column:factor_id"`
	Secret              string     `json:"-" gorm:"not null;column:secret"`
	EnrollmentStartedAt time.Time  `json:"enrollment_started_at" gorm:"not null;column:enrollment_started_at"`
	ConfirmedAt         *time.Time `json:"confirmed_at" gorm:"column:confirmed_at"`
	LastUsedStep        int64      `json:"-" gorm:"not null;default:0;column:last_used_step"`
	User                *User      `json:"-" gorm:"foreignKey:UserID;constraint:OnDelete:CASCADE"`
}

// TableName keeps the table name singular, matching the one-row-per-user shape.
func (UserTOTP) TableName() string { return "user_totp" }

// UserRecoveryCode is one single-use two-factor recovery code. Only the
// SHA-256 hash of the code is stored; UsedAt is set when it is redeemed.
type UserRecoveryCode struct {
	ID        string     `json:"id" gorm:"primaryKey"`
	UserID    string     `json:"user_id" gorm:"not null;column:user_id;uniqueIndex:idx_recovery_code_user_hash,priority:1"`
	CodeHash  string     `json:"-" gorm:"not null;column:code_hash;uniqueIndex:idx_recovery_code_user_hash,priority:2"`
	UsedAt    *time.Time `json:"used_at" gorm:"column:used_at"`
	CreatedAt time.Time  `json:"created_at" gorm:"autoCreateTime"`
	User      *User      `json:"-" gorm:"foreignKey:UserID;constraint:OnDelete:CASCADE"`
}

// Session represents an active user session. AuthProvider records the
// credential used for this session and is empty for sessions created before
// credential provenance was recorded.
type Session struct {
	ID           string    `json:"id" gorm:"primaryKey"`
	UserID       string    `json:"user_id" gorm:"not null;index;column:user_id"`
	Token        string    `json:"-" gorm:"not null;uniqueIndex"`
	AuthProvider string    `json:"-" gorm:"not null;default:''"`
	ExpiresAt    time.Time `json:"expires_at" gorm:"not null;index"`
	CreatedAt    time.Time `json:"created_at" gorm:"autoCreateTime"`
	User         *User     `json:"user,omitempty" gorm:"foreignKey:UserID;constraint:OnDelete:CASCADE"`
}

// ServerSnapshot represents a volume snapshot taken before modpack updates or upgrades (MINE-23)
type ServerSnapshot struct {
	ID        string    `json:"id" gorm:"primaryKey"`
	ServerID  string    `json:"server_id" gorm:"not null;index;column:server_id"`
	Name      string    `json:"name" gorm:"not null"`
	Reason    string    `json:"reason" gorm:"column:reason"`
	FilePath  string    `json:"file_path" gorm:"not null;column:file_path"`
	SizeBytes int64     `json:"size_bytes" gorm:"column:size_bytes"`
	FileCount int       `json:"file_count" gorm:"column:file_count"`
	CreatedAt time.Time `json:"created_at" gorm:"autoCreateTime;index"`
	Server    *Server   `json:"-" gorm:"foreignKey:ServerID;constraint:OnDelete:CASCADE"`
}

// StagedApplyMode defines when a staged config change takes effect.
type StagedApplyMode string

const (
	StagedApplyOnRestart StagedApplyMode = "on_restart" // applied on the next explicit restart
	StagedApplyScheduled StagedApplyMode = "scheduled"  // legacy cron row; the scheduler tick does not apply it
	StagedApplyAtTime    StagedApplyMode = "at_time"    // waits for an absolute time, then one restart
	StagedApplyIdle      StagedApplyMode = "idle"       // waits until the server has been empty, then one restart
)

// UpdateWindow is the single apply window for a server's open batch.
type UpdateWindow string

const (
	UpdateWindowNextRestart UpdateWindow = "next_restart"
	UpdateWindowAtTime      UpdateWindow = "at_time"
	UpdateWindowIdle        UpdateWindow = "idle"
)

const (
	UpdateBatchOpen      = "open"
	UpdateBatchApplied   = "applied"
	UpdateBatchDiscarded = "discarded"
)

// StagedStatus defines the lifecycle state of a staged config or runtime
// change. Consumed marks an applied runtime engine row whose replacement was
// already performed, so it no longer requests another recreate.
type StagedStatus string

const (
	StagedStatusStaged     StagedStatus = "staged"
	StagedStatusApplied    StagedStatus = "applied"
	StagedStatusConsumed   StagedStatus = "consumed"
	StagedStatusDiscarded  StagedStatus = "discarded"
	StagedStatusRolledBack StagedStatus = "rolled_back"
)

// StagedConfigChange records a config change made to an instance regardless of
// its operational state. Payload holds the diff vs the live ServerConfig at
// stage time (JSON object of ServerConfig json field names to values).
// A future at_time or idle row stays staged across an incidental restart.
// The scheduler tick does not merge a due cron row into the live config.
// Remaining work: the window executor that restarts once (OSS-285), RBAC-gated
// approvals, and audit linkage.
type StagedConfigChange struct {
	ID              string          `json:"id" gorm:"primaryKey"`
	ServerID        string          `json:"server_id" gorm:"not null;index;column:server_id"`
	BatchID         string          `json:"batch_id,omitempty" gorm:"index;column:batch_id"`
	Payload         string          `json:"payload" gorm:"type:text;column:payload"`                             // JSON diff vs live config
	BasePayload     string          `json:"base_payload,omitempty" gorm:"type:text;column:base_payload"`         // live values of touched keys at stage time
	PreviousPayload string          `json:"previous_payload,omitempty" gorm:"type:text;column:previous_payload"` // JSON diff of previous values before apply (SCH-1)
	ApplyMode       StagedApplyMode `json:"apply_mode" gorm:"not null;column:apply_mode"`
	CronExpr        string          `json:"cron_expr" gorm:"column:cron_expr"` // required when ApplyMode == scheduled
	ApplyAt         *time.Time      `json:"apply_at,omitempty" gorm:"column:apply_at"`
	IdleMinutes     int             `json:"idle_minutes,omitempty" gorm:"column:idle_minutes"`
	Status          StagedStatus    `json:"status" gorm:"not null;default:staged;index"`
	CreatedAt       time.Time       `json:"created_at" gorm:"autoCreateTime;index"`
	AppliedAt       *time.Time      `json:"applied_at,omitempty" gorm:"column:applied_at"`
	RolledBackAt    *time.Time      `json:"rolled_back_at,omitempty" gorm:"column:rolled_back_at"`
	Server          *Server         `json:"-" gorm:"foreignKey:ServerID;constraint:OnDelete:CASCADE"`
}

// Runtime patch field names. They identify Server-owned runtime fields in a
// StagedRuntimeChange payload and stay separate from ServerConfig json keys.
const (
	RuntimeFieldName          = "name"
	RuntimeFieldMCVersion     = "mc_version"
	RuntimeFieldModLoader     = "mod_loader"
	RuntimeFieldLoaderVersion = "loader_version"
	RuntimeFieldDockerImage   = "docker_image"
	RuntimeFieldMemory        = "memory"
)

// RuntimePatchFields lists every field a typed runtime patch may carry.
var RuntimePatchFields = []string{
	RuntimeFieldName,
	RuntimeFieldMCVersion,
	RuntimeFieldModLoader,
	RuntimeFieldLoaderVersion,
	RuntimeFieldDockerImage,
	RuntimeFieldMemory,
}

// StagedRuntimeChange records a typed Server runtime patch waiting in the
// server's one open update batch. Payload is a JSON object of RuntimeField*
// keys to values. BasePayload captures the live values of the touched fields
// at stage time, so publication can refuse a field that moved underneath it.
// Name-only patches update the display name and never request a recreate;
// engine patches (version, loader, loader pin, image) do.
type StagedRuntimeChange struct {
	ID              string `json:"id" gorm:"primaryKey"`
	ServerID        string `json:"server_id" gorm:"not null;index;column:server_id"`
	BatchID         string `json:"batch_id" gorm:"not null;index;column:batch_id"`
	Payload         string `json:"payload" gorm:"type:text;column:payload"`
	BasePayload     string `json:"base_payload,omitempty" gorm:"type:text;column:base_payload"`
	PreviousPayload string `json:"previous_payload,omitempty" gorm:"type:text;column:previous_payload"`
	// ConfigMirrorPayload records the pre-publication ServerConfig memory
	// mirrors for a patch that touched memory. It is empty on legacy rows and
	// on patches that did not touch memory.
	ConfigMirrorPayload string       `json:"config_mirror_payload,omitempty" gorm:"type:text;column:config_mirror_payload"`
	Status              StagedStatus `json:"status" gorm:"not null;default:staged;index"`
	CreatedAt           time.Time    `json:"created_at" gorm:"autoCreateTime;index"`
	AppliedAt           *time.Time   `json:"applied_at,omitempty" gorm:"column:applied_at"`
	RolledBackAt        *time.Time   `json:"rolled_back_at,omitempty" gorm:"column:rolled_back_at"`
	Server              *Server      `json:"-" gorm:"foreignKey:ServerID;constraint:OnDelete:CASCADE"`
}

// StagedRoutingChange records a typed Server routing patch waiting in the
// server's one open update batch. Payload is a JSON object of routingpatch
// hostname/listener keys. BasePayload captures the live routing values at stage
// time, so publication can refuse a value that moved underneath it. Routing
// rows are deliberately separate from StagedRuntimeChange: runtime publication
// must never see or recreate a container for a routing-only item.
type StagedRoutingChange struct {
	ID              string       `json:"id" gorm:"primaryKey"`
	ServerID        string       `json:"server_id" gorm:"not null;index;column:server_id"`
	BatchID         string       `json:"batch_id" gorm:"not null;index;column:batch_id"`
	Payload         string       `json:"payload" gorm:"type:text;column:payload"`
	BasePayload     string       `json:"base_payload,omitempty" gorm:"type:text;column:base_payload"`
	PreviousPayload string       `json:"previous_payload,omitempty" gorm:"type:text;column:previous_payload"`
	Status          StagedStatus `json:"status" gorm:"not null;default:staged;index"`
	CreatedAt       time.Time    `json:"created_at" gorm:"autoCreateTime;index"`
	AppliedAt       *time.Time   `json:"applied_at,omitempty" gorm:"column:applied_at"`
	Server          *Server      `json:"-" gorm:"foreignKey:ServerID;constraint:OnDelete:CASCADE"`
}

// ServerUpdateBatch is the one open set of staged updates for a server.
// OpenKey is the server id while the batch is open and nil afterward, so two
// open batches for the same server cannot be inserted.
type ServerUpdateBatch struct {
	ID          string     `json:"id" gorm:"primaryKey"`
	ServerID    string     `json:"server_id" gorm:"not null;index;column:server_id"`
	OpenKey     *string    `json:"-" gorm:"uniqueIndex;column:open_key"`
	Window      string     `json:"window" gorm:"not null"`
	ApplyAt     *time.Time `json:"apply_at,omitempty" gorm:"column:apply_at"`
	IdleMinutes int        `json:"idle_minutes,omitempty" gorm:"column:idle_minutes"`
	IdleSince   *time.Time `json:"idle_since,omitempty" gorm:"column:idle_since"`
	Status      string     `json:"status" gorm:"not null;index"`
	// SealedAt stops admission while a publication leaves durable applied rows
	// without a confirmed lifecycle outcome. PublishedAt records acceptance of
	// the batch's runtime publication so retries finish cleanup without
	// republishing.
	SealedAt    *time.Time `json:"sealed_at,omitempty" gorm:"column:sealed_at"`
	PublishedAt *time.Time `json:"published_at,omitempty" gorm:"column:published_at"`
	// Revision increments when the batch window changes. It is the optimistic
	// token for schedule edits; legacy rows start at zero.
	Revision  int64     `json:"revision" gorm:"not null;default:0;column:revision"`
	CreatedAt time.Time `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt time.Time `json:"updated_at" gorm:"autoUpdateTime"`
}

// UpdateBatchReceipt is the open batch identity committed by the same staging
// transaction that wrote the item. A caller joins this exact identity on its
// next stage instead of guessing from a later read that another surface may
// have replaced.
type UpdateBatchReceipt struct {
	BatchID  string
	Revision int64
}

// Staged content kinds and actions. Bytes for install and replace live under
// the server data root at .carbon-panel/staged, never in mods, datapacks, or
// the world, until a later apply window copies them.
const (
	StagedKindMod      = "mod"
	StagedKindDatapack = "datapack"
	StagedKindFile     = "file"
	StagedKindModpack  = "modpack"
	StagedKindModule   = "module"

	StagedActionInstall = "install"
	StagedActionReplace = "replace"
	StagedActionDelete  = "delete"
)

// StagedContentChange is one mod, datapack, or file edit waiting in a batch.
// StagePath is empty for a delete, which records the live path to remove later.
type StagedContentChange struct {
	ID         string `json:"id" gorm:"primaryKey"`
	ServerID   string `json:"server_id" gorm:"not null;index;column:server_id"`
	BatchID    string `json:"batch_id" gorm:"not null;index;column:batch_id"`
	Kind       string `json:"kind" gorm:"not null"`
	Action     string `json:"action" gorm:"not null"`
	TargetPath string `json:"target_path" gorm:"not null;column:target_path"`
	StagePath  string `json:"stage_path,omitempty" gorm:"column:stage_path"`
	FileName   string `json:"file_name" gorm:"column:file_name"`
	// ExpectedLiveSha512 is the installed digest observed when a reviewed
	// update was staged. Publish must recheck it so a later local edit cannot
	// be silently overwritten by a delayed apply. Empty means no precondition.
	ExpectedLiveSha512 string `json:"expected_live_sha512,omitempty" gorm:"column:expected_live_sha512"`
	// ReviewedRuntimeLoader and ReviewedRuntimeVersion record the normalized
	// effective Docker target the reviewed candidate was admitted against.
	// Publication revalidates this durable target before any live-tree
	// mutation so a later config or Docker override change cannot publish the
	// jar onto a runtime it was never verified against. A reviewed row without
	// them predates durable target admission and must be reviewed again.
	ReviewedRuntimeLoader  string `json:"reviewed_runtime_loader,omitempty" gorm:"column:reviewed_runtime_loader"`
	ReviewedRuntimeVersion string `json:"reviewed_runtime_version,omitempty" gorm:"column:reviewed_runtime_version"`
	// ApprovedSha512 is the provider release digest the operator reviewed and
	// the staged payload bytes were verified against at admission. Publication
	// requires this durable value to match the payload and provider
	// revalidation; a row without it predates durable approval and must be
	// re-reviewed instead of deriving approval from a mutable sidecar.
	ApprovedSha512 string `json:"approved_sha512,omitempty" gorm:"column:approved_sha512"`
	// ApprovedProvider, ApprovedProjectID, ApprovedVersionID and
	// ApprovedFilename are the durable provider release identity the operator
	// approved at admission. Publication revalidates this identity, not the
	// mutable sidecar, so a sidecar rewritten to a different release that
	// happens to carry the same bytes cannot substitute its provider identity.
	ApprovedProvider  string       `json:"approved_provider,omitempty" gorm:"column:approved_provider"`
	ApprovedProjectID string       `json:"approved_project_id,omitempty" gorm:"column:approved_project_id"`
	ApprovedVersionID string       `json:"approved_version_id,omitempty" gorm:"column:approved_version_id"`
	ApprovedFilename  string       `json:"approved_filename,omitempty" gorm:"column:approved_filename"`
	Status            StagedStatus `json:"status" gorm:"not null;index"`
	CreatedAt         time.Time    `json:"created_at" gorm:"autoCreateTime"`
	AppliedAt         *time.Time   `json:"applied_at,omitempty" gorm:"column:applied_at"`
	Server            *Server      `json:"-" gorm:"foreignKey:ServerID;constraint:OnDelete:CASCADE"`
}

// TaskType defines the type of scheduled task
type TaskType string

const (
	TaskTypeCommand       TaskType = "command"        // Execute an RCON command
	TaskTypeBackup        TaskType = "backup"         // Create a backup
	TaskTypeRestart       TaskType = "restart"        // Restart the server
	TaskTypeStart         TaskType = "start"          // Start the server
	TaskTypeStop          TaskType = "stop"           // Stop the server
	TaskTypeScript        TaskType = "script"         // Run a custom script
	TaskTypeWebhook       TaskType = "webhook"        // Send an HTTP webhook
	TaskTypeModpackUpdate TaskType = "modpack_update" // Periodically fetch and update modpack from Git/source
	TaskTypeModUpdate     TaskType = "mod_update"     // Opt-in automatic/scheduled mod updates using the shared planner
	TaskTypeChunkyPregen  TaskType = "chunky_pregen"  // Automated background Chunky radius pre-generation task runner
)

// ModUpdateTaskConfig is the JSON payload of a mod_update ScheduledTask. It is
// an opt-in policy: a task without Enabled never stages anything.
type ModUpdateTaskConfig struct {
	Enabled          bool     `json:"enabled"`
	ExcludedProjects []string `json:"excluded_projects,omitempty"`
	MaxUpdatesPerRun int      `json:"max_updates_per_run,omitempty"`
	SkipWhenRunning  bool     `json:"skip_when_running,omitempty"`
	Window           string   `json:"window,omitempty"`
	IdleMinutes      int      `json:"idle_minutes,omitempty"`
}

// TaskStatus defines the status of a scheduled task
type TaskStatus string

const (
	TaskStatusEnabled  TaskStatus = "enabled"  // Task is active and will run
	TaskStatusDisabled TaskStatus = "disabled" // Task exists but won't run
	TaskStatusPaused   TaskStatus = "paused"   // Temporarily paused
)

// ScheduleType defines how the task is scheduled
type ScheduleType string

const (
	ScheduleTypeCron     ScheduleType = "cron"     // Cron expression (e.g., "0 * * * *")
	ScheduleTypeInterval ScheduleType = "interval" // Fixed interval in seconds
	ScheduleTypeOnce     ScheduleType = "once"     // Run once at specific time
	ScheduleTypeEvent    ScheduleType = "event"    // Triggered by a server event
)

// ScheduledTask represents a scheduled task for a server
type ScheduledTask struct {
	ID          string       `json:"id" gorm:"primaryKey"`
	ServerID    string       `json:"server_id" gorm:"not null;index;column:server_id"`
	Name        string       `json:"name" gorm:"not null"`
	Description string       `json:"description"`
	TaskType    TaskType     `json:"task_type" gorm:"not null;column:task_type"`
	Status      TaskStatus   `json:"status" gorm:"not null;default:enabled"`
	Schedule    ScheduleType `json:"schedule" gorm:"not null"`

	// Schedule configuration
	CronExpr      string                  `json:"cron_expr" gorm:"column:cron_expr"`                           // For cron schedule type
	IntervalSecs  int                     `json:"interval_secs" gorm:"column:interval_secs"`                   // For interval schedule type
	RunAt         *time.Time              `json:"run_at" gorm:"column:run_at"`                                 // For once schedule type
	EventTriggers []v1.TriggeredEventType `json:"event_triggers" gorm:"column:event_triggers;serializer:json"` // For event schedule type
	NextRun       *time.Time              `json:"next_run" gorm:"index;column:next_run"`                       // Computed next run time
	LastRun       *time.Time              `json:"last_run" gorm:"column:last_run"`                             // Last execution time
	Timezone      string                  `json:"timezone" gorm:"default:UTC"`                                 // Timezone for schedule

	// Task-specific configuration (JSON)
	Config string `json:"config" gorm:"type:text"` // JSON config based on task type

	// Execution settings
	Timeout       int  `json:"timeout" gorm:"default:300"`          // Timeout in seconds (default 5 min)
	RetryCount    int  `json:"retry_count" gorm:"default:0"`        // Number of retries on failure
	RetryDelay    int  `json:"retry_delay" gorm:"default:60"`       // Delay between retries in seconds
	RequireOnline bool `json:"require_online"`                      // Only run if server is online
	FailureNotify bool `json:"failure_notify" gorm:"default:false"` // Notify on failure (future feature)

	// Chain settings (MINE-142): tasks with the same ParentTaskID run in
	// StepOrder after the parent completes. A parent failure aborts the
	// chain unless the failed task has ContinueOnFailure.
	ParentTaskID      *string `json:"parent_task_id" gorm:"index;column:parent_task_id"`
	StepOrder         int     `json:"step_order" gorm:"default:0;column:step_order"`
	TimeOffsetSecs    int     `json:"time_offset_secs" gorm:"default:0;column:time_offset_secs"`
	ContinueOnFailure bool    `json:"continue_on_failure" gorm:"default:false;column:continue_on_failure"`

	// RestartOwedSince is when a modpack run of this task ended a copy whose restart
	// it put off. The restart is owed while the server has not started since.
	RestartOwedSince *time.Time `json:"restart_owed_since" gorm:"column:restart_owed_since"`

	CreatedAt time.Time `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt time.Time `json:"updated_at" gorm:"autoUpdateTime"`

	Server *Server `json:"-" gorm:"foreignKey:ServerID;constraint:OnDelete:CASCADE"`
}

// ActivityLog is an append-only audit trail. A server-scoped action can have
// a different subject, such as the target of a moderation action.
type ActivityLog struct {
	ID         string `json:"id" gorm:"primaryKey"`
	ActorID    string `json:"actor_id" gorm:"index;column:actor_id"`
	ActorName  string `json:"actor_name" gorm:"column:actor_name"`
	IP         string `json:"ip"`
	Event      string `json:"event" gorm:"not null;index"`
	SubjectTyp string `json:"subject_type" gorm:"index;column:subject_type"` // e.g. "server", "user"
	SubjectID  string `json:"subject_id" gorm:"index;column:subject_id"`
	ServerID   string `json:"server_id" gorm:"index;column:server_id"`
	Properties string `json:"properties" gorm:"type:text"` // JSON details
	// RequestID is the client request id of a journaled lifecycle operation,
	// so an activity row can be joined to the matching journal row. Empty
	// when the event is not tied to a journaled mutation.
	RequestID string `json:"request_id" gorm:"index;size:128;column:request_id"`

	CreatedAt time.Time `json:"created_at" gorm:"autoCreateTime;index"`
}

// ServerSubuser grants a non-admin user scoped permissions on one server
// (MINE-139). Permissions holds "resource.action" strings, e.g.
// "servers.start". Grants never exceed what the panel offers; admins bypass.
type ServerSubuser struct {
	ServerID    string `json:"server_id" gorm:"primaryKey;column:server_id"`
	UserID      string `json:"user_id" gorm:"primaryKey;column:user_id"`
	Permissions string `json:"permissions" gorm:"type:text"` // JSON array of "resource.action"

	CreatedAt time.Time `json:"created_at" gorm:"autoCreateTime"`
}

// ServerBlueprint is an importable server flavor seed (MINE-143, egg
// equivalent): loader + version + image + default env for one-click create.
type ServerBlueprint struct {
	ID          string    `json:"id" gorm:"primaryKey"`
	Name        string    `json:"name" gorm:"not null;uniqueIndex"`
	Description string    `json:"description"`
	ModLoader   ModLoader `json:"mod_loader" gorm:"not null"`
	MCVersion   string    `json:"mc_version" gorm:"not null;column:mc_version"`
	DockerImage string    `json:"docker_image" gorm:"column:docker_image"` // override; empty = auto
	DefaultEnv  string    `json:"default_env" gorm:"type:text;column:default_env"`
	Builtin     bool      `json:"builtin" gorm:"default:false"`

	CreatedAt time.Time `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt time.Time `json:"updated_at" gorm:"autoUpdateTime"`
}

// BackupRecord tracks an on-disk backup archive (MINE-138). The archive
// itself lives under the backup dir; this row carries integrity + lock state.
type BackupRecord struct {
	ID        string `json:"id" gorm:"primaryKey"`
	ServerID  string `json:"server_id" gorm:"not null;index;column:server_id"`
	Name      string `json:"name" gorm:"not null"`
	Path      string `json:"path" gorm:"not null"`
	SizeBytes int64  `json:"size_bytes" gorm:"column:size_bytes"`
	SHA256    string `json:"sha256"`
	Locked    bool   `json:"locked" gorm:"default:false"`
	Status    string `json:"status" gorm:"default:complete"`      // complete, restoring, deleting, failed
	RemoteKey string `json:"remote_key" gorm:"column:remote_key"` // S3 object key when offloaded (MINE-138)
	// Encrypted marks an authenticated-encrypted artifact (OSS-236);
	// EncryptionKeyID is the non-secret key label recorded for rotation and
	// recovery.
	Encrypted       bool   `json:"encrypted" gorm:"default:false"`
	EncryptionKeyID string `json:"encryption_key_id" gorm:"column:encryption_key_id"`

	CreatedAt time.Time `json:"created_at" gorm:"autoCreateTime;index"`
}

// BackupUploadAttempt records an unsettled provider operation. It has no
// cascading relationship to the backup catalog, so retention can retire a
// backup without erasing the identity of a possibly published object.
type BackupUploadAttempt struct {
	BackupID      string `gorm:"primaryKey"`
	ServerID      string `gorm:"not null;index:backup_upload_recovery"`
	Backend       string `gorm:"not null;uniqueIndex:backup_upload_target;index:backup_upload_recovery"`
	ObjectKey     string `gorm:"not null;uniqueIndex:backup_upload_target;index"`
	SizeBytes     int64  `gorm:"not null"`
	SHA256        string `gorm:"not null"`
	CreatedAt     time.Time
	LastCheckedAt *time.Time
}

// ExecutionStatus defines the status of a task execution
type ExecutionStatus string

const (
	ExecutionStatusPending   ExecutionStatus = "pending"   // Queued for execution
	ExecutionStatusRunning   ExecutionStatus = "running"   // Currently executing
	ExecutionStatusCompleted ExecutionStatus = "completed" // Finished successfully
	ExecutionStatusFailed    ExecutionStatus = "failed"    // Failed with error
	ExecutionStatusSkipped   ExecutionStatus = "skipped"   // Skipped (e.g., server offline)
	ExecutionStatusCancelled ExecutionStatus = "cancelled" // Cancelled by user
	ExecutionStatusTimeout   ExecutionStatus = "timeout"   // Timed out
)

// TaskExecution represents a single execution of a scheduled task
type TaskExecution struct {
	ID        string          `json:"id" gorm:"primaryKey"`
	TaskID    string          `json:"task_id" gorm:"not null;index;column:task_id"`
	ServerID  string          `json:"server_id" gorm:"not null;index;column:server_id"`
	Status    ExecutionStatus `json:"status" gorm:"not null"`
	StartedAt time.Time       `json:"started_at" gorm:"not null;column:started_at"`
	EndedAt   *time.Time      `json:"ended_at" gorm:"column:ended_at"`
	Duration  int64           `json:"duration" gorm:"default:0"`                   // Duration in milliseconds
	Output    string          `json:"output" gorm:"type:text"`                     // Output or result
	Error     string          `json:"error" gorm:"type:text"`                      // Error message if failed
	RetryNum  int             `json:"retry_num" gorm:"default:0;column:retry_num"` // Which retry attempt (0 = first try)
	Trigger   string          `json:"trigger" gorm:"default:scheduled"`            // "scheduled", "manual", "startup"

	Task   *ScheduledTask `json:"-" gorm:"foreignKey:TaskID;constraint:OnDelete:CASCADE"`
	Server *Server        `json:"-" gorm:"foreignKey:ServerID;constraint:OnDelete:CASCADE"`
}

// ModuleTemplateType defines whether a module template is built-in or custom
type ModuleTemplateType string

const (
	ModuleTemplateTypeBuiltin ModuleTemplateType = "builtin"
	ModuleTemplateTypeCustom  ModuleTemplateType = "custom"
)

// ModuleStatus defines the runtime state of a module
type ModuleStatus string

const (
	ModuleStatusStopped  ModuleStatus = "stopped"
	ModuleStatusStarting ModuleStatus = "starting"
	ModuleStatusRunning  ModuleStatus = "running"
	ModuleStatusStopping ModuleStatus = "stopping"
	ModuleStatusError    ModuleStatus = "error"
	ModuleStatusCreating ModuleStatus = "creating"
)

// ModuleTemplate represents a blueprint for creating modules
type ModuleTemplate struct {
	ID              string             `json:"id" gorm:"primaryKey"`
	Name            string             `json:"name" gorm:"not null;uniqueIndex"`
	Description     string             `json:"description"`
	Type            ModuleTemplateType `json:"type" gorm:"not null;default:custom"`
	DockerImage     string             `json:"docker_image" gorm:"not null;column:docker_image"`
	DefaultEnv      string             `json:"default_env" gorm:"type:text;column:default_env"` // JSON map of default env vars
	DefaultVolumes  string             `json:"default_volumes" gorm:"type:text;column:default_volumes"`
	HealthCheckPath string             `json:"health_check_path" gorm:"column:health_check_path"`
	HealthCheckPort int                `json:"health_check_port" gorm:"column:health_check_port"`
	RequiresServer  bool               `json:"requires_server" gorm:"default:true;column:requires_server"`
	SupportsProxy   bool               `json:"supports_proxy" gorm:"default:true;column:supports_proxy"`
	Icon            string             `json:"icon"`
	Category        string             `json:"category"`
	Documentation   string             `json:"documentation"`
	CreatedAt       time.Time          `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt       time.Time          `json:"updated_at" gorm:"autoUpdateTime"`

	// Port configuration: host:container, tcp/udp, proxy
	Ports []*v1.ModulePort `json:"ports" gorm:"column:ports;serializer:json"`

	// Suggested module dependencies
	SuggestedDependencies []string `json:"suggested_dependencies" gorm:"column:suggested_dependencies;serializer:json"`

	// Default event hooks for server lifecycle integration
	DefaultHooks []*v1.ModuleEventHook `json:"default_hooks" gorm:"column:default_hooks;serializer:json"`

	// Display metadata (key:value pairs for notes, instructions, links, etc.)
	Metadata map[string]string `json:"metadata" gorm:"column:metadata;serializer:json"`

	// Optional command to run in the container (overrides image CMD, not ENTRYPOINT)
	DefaultCmd string `json:"default_cmd" gorm:"column:default_cmd"`

	// Default access URL templates
	DefaultAccessUrls []string `json:"default_access_urls" gorm:"column:default_access_urls;serializer:json"`

	// Default resource limits
	DefaultMemory int `json:"default_memory" gorm:"column:default_memory;default:512"` // Default memory in MB

	// Default UID/GID for container user
	DefaultUID string `json:"default_uid" gorm:"column:default_uid;default:''"`
	DefaultGID string `json:"default_gid" gorm:"column:default_gid;default:''"`

	// Init command to exec inside the container after start
	DefaultInitCommand      string `json:"default_init_command" gorm:"column:default_init_command;default:''"`
	DefaultInitCommandDelay int    `json:"default_init_command_delay" gorm:"column:default_init_command_delay;default:0"`
	DefaultRestartAfterInit bool   `json:"default_restart_after_init" gorm:"column:default_restart_after_init;default:false"`
}

// Module represents a running instance of a module template attached to a server
type Module struct {
	ID          string       `json:"id" gorm:"primaryKey"`
	Name        string       `json:"name" gorm:"not null"`
	ServerID    string       `json:"server_id" gorm:"not null;index;column:server_id"`
	TemplateID  string       `json:"template_id" gorm:"not null;index;column:template_id"`
	NodeID      string       `json:"node_id" gorm:"column:node_id;default:'default'"`
	ContainerID string       `json:"container_id" gorm:"column:container_id"`
	Status      ModuleStatus `json:"status" gorm:"not null;default:stopped"`
	// PendingStartContainerID is the container whose start is not finished: its
	// proxy route or init command may be missing. It counts only while
	// ContainerID equals it. UpdateModuleStartState sets it for a start and
	// clears it for a stop. ClearModulePendingStart clears it once the start is
	// finished, and RecordModuleStopped for a stop whose caller has left.
	PendingStartContainerID string `json:"-" gorm:"column:pending_start_container_id"`
	// ManagedBlueMapWebapp is server-owned install provenance. An empty value
	// keeps the original template and renderer behavior for historical rows.
	ManagedBlueMapWebapp string `json:"-" gorm:"column:managed_bluemap_webapp;not null;default:''"`

	// Instance configuration (JSON - merged with template defaults)
	Config          string `json:"config" gorm:"type:text"`
	EnvOverrides    string `json:"env_overrides" gorm:"type:text;column:env_overrides"`
	VolumeOverrides string `json:"volume_overrides" gorm:"type:text;column:volume_overrides"`

	// Resource limits
	Memory   int     `json:"memory" gorm:"default:512"`
	CPULimit float64 `json:"cpu_limit" gorm:"column:cpu_limit"`

	// Container user (supports alias substitution, e.g. "{{host.uid}}")
	UID string `json:"uid" gorm:"column:uid;default:''"`
	GID string `json:"gid" gorm:"column:gid;default:''"`

	// Lifecycle
	AutoStart             bool   `json:"auto_start" gorm:"default:false;column:auto_start"`
	FollowServerLifecycle bool   `json:"follow_server_lifecycle" gorm:"default:true;column:follow_server_lifecycle"`
	Detached              bool   `json:"detached" gorm:"default:false"`
	DataPath              string `json:"data_path" gorm:"column:data_path"`

	// Timestamps
	CreatedAt   time.Time  `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt   time.Time  `json:"updated_at" gorm:"autoUpdateTime"`
	LastStarted *time.Time `json:"last_started" gorm:"column:last_started"`

	// Port configuration: host:container, tcp/udp, proxy
	Ports []*v1.ModulePort `json:"ports" gorm:"column:ports;serializer:json"`

	// Module dependencies (started before this module)
	Dependencies []*v1.ModuleDependency `json:"dependencies" gorm:"column:dependencies;serializer:json"`

	// Health check configuration for dependency waiting
	HealthCheckInterval int `json:"health_check_interval" gorm:"column:health_check_interval;default:30"`
	HealthCheckTimeout  int `json:"health_check_timeout" gorm:"column:health_check_timeout;default:5"`
	HealthCheckRetries  int `json:"health_check_retries" gorm:"column:health_check_retries;default:3"`

	// Event hooks for server lifecycle integration
	EventHooks []*v1.ModuleEventHook `json:"event_hooks" gorm:"column:event_hooks;serializer:json"`

	// Instance metadata (merged with/overrides template metadata)
	Metadata map[string]string `json:"metadata" gorm:"column:metadata;serializer:json"`

	// HostExtensionApproval is the persisted module-scoped marker for the named
	// host-extension provisioning exception. It is JSON and deliberately not
	// part of the module RPC surface, so a caller cannot forge it through
	// Metadata. Empty means no grant.
	HostExtensionApproval string `json:"-" gorm:"column:host_extension_approval;type:text"`

	// Optional command override (overrides template's default_cmd)
	CmdOverride string `json:"cmd_override" gorm:"column:cmd_override"`

	// Init command to exec inside the container after start
	InitCommand      string `json:"init_command" gorm:"column:init_command;default:''"`
	InitCommandDelay int    `json:"init_command_delay" gorm:"column:init_command_delay;default:0"`
	RestartAfterInit bool   `json:"restart_after_init" gorm:"column:restart_after_init;default:false"`

	// Access URL templates
	AccessUrls []string `json:"access_urls" gorm:"column:access_urls;serializer:json"`

	// Creator tracking and module API token
	CreatedBy      string `json:"created_by" gorm:"column:created_by"`
	TokenID        string `json:"token_id" gorm:"column:token_id"`
	TokenPlaintext string `json:"-" gorm:"column:token_plaintext"`

	// Relationships
	Server   *Server         `json:"-" gorm:"foreignKey:ServerID;constraint:OnDelete:CASCADE"`
	Template *ModuleTemplate `json:"-" gorm:"foreignKey:TemplateID;constraint:OnDelete:RESTRICT"`

	// Runtime stats (not persisted)
	MemoryUsage float64 `json:"memory_usage" gorm:"-"`
	CPUPercent  float64 `json:"cpu_percent" gorm:"-"`
}

// NodeStatus defines the health and connectivity status of a Docker node
type NodeStatus string

const (
	NodeStatusOnline  NodeStatus = "online"
	NodeStatusOffline NodeStatus = "offline"
	NodeStatusError   NodeStatus = "error"
)

// NodeTransport values record which control path owns a node. Legacy Docker
// endpoint nodes are never routable through the versioned node-control contract
// until an operator explicitly migrates them.
const (
	NodeTransportLegacy       = "legacy"
	NodeTransportManagedAgent = "managed_agent"
)

// NodeEnrollmentState values mirror NodeEnrollmentState in the versioned
// node_control.proto contract. They describe credential lifecycle, not task
// state, and never contain secret material.
const (
	NodeEnrollmentStateLegacy     = "legacy"
	NodeEnrollmentStatePending    = "pending"
	NodeEnrollmentStateActive     = "active"
	NodeEnrollmentStateExpired    = "expired"
	NodeEnrollmentStateRevoked    = "revoked"
	NodeEnrollmentStateSuperseded = "superseded"
)

// Node represents a remote or local Docker daemon host
type Node struct {
	ID            string     `json:"id" gorm:"primaryKey"`
	Name          string     `json:"name" gorm:"not null;uniqueIndex"`
	Host          string     `json:"host" gorm:"not null"` // e.g. "unix:///var/run/docker.sock", "tcp://192.168.1.50:2376", "ssh://user@host"
	AdvertisedIP  string     `json:"advertised_ip" gorm:"column:advertised_ip"`
	TLSCACert     string     `json:"tls_ca_cert,omitempty" gorm:"column:tls_ca_cert;type:text"`
	TLSCert       string     `json:"tls_cert,omitempty" gorm:"column:tls_cert;type:text"`
	TLSKey        string     `json:"tls_key,omitempty" gorm:"column:tls_key;type:text"`
	TLSEnabled    bool       `json:"tls_enabled" gorm:"column:tls_enabled;default:false"`
	TLSSkipVerify bool       `json:"tls_skip_verify" gorm:"column:tls_skip_verify;default:false"`
	MaxMemoryMB   int64      `json:"max_memory_mb" gorm:"column:max_memory_mb;default:0"` // 0 = unlimited
	MaxServers    int        `json:"max_servers" gorm:"column:max_servers;default:0"`     // 0 = unlimited
	Enabled       bool       `json:"enabled" gorm:"not null;default:true"`
	Status        NodeStatus `json:"status" gorm:"not null;default:'offline'"`
	IsLocal       bool       `json:"is_local" gorm:"column:is_local;default:false"`
	// StorageRoot is the node-side root where server data directories live on
	// shared storage (ADR 0005). Empty when the node has no shared storage.
	StorageRoot string `json:"storage_root,omitempty" gorm:"column:storage_root"`
	// ControllerStorageRoot is where the controller mounts that same storage.
	// Empty means the paths are identical on both sides (defaults to StorageRoot).
	ControllerStorageRoot string `json:"controller_storage_root,omitempty" gorm:"column:controller_storage_root"`
	// EndpointGeneration increases when the Docker host or TLS material changes.
	// An operation records the value it observed so a later endpoint is not
	// mistaken for this one.
	EndpointGeneration int64 `json:"endpoint_generation" gorm:"column:endpoint_generation;default:1"`
	// DaemonID is the Docker daemon id accepted for this endpoint. Empty until
	// the first successful observation. A different id is not accepted silently.
	DaemonID string `json:"daemon_id,omitempty" gorm:"column:daemon_id"`

	// Managed node control contract ownership (ADR 0019). These columns are
	// metadata only: fingerprints, generations and a versioned capability
	// snapshot. No token, key or other secret material is persisted here.
	Transport            string     `json:"transport" gorm:"column:transport;default:'legacy'"`
	EnrollmentState      string     `json:"enrollment_state" gorm:"column:enrollment_state;default:'legacy'"`
	EnrollmentID         string     `json:"enrollment_id,omitempty" gorm:"column:enrollment_id;default:''"`
	EnrollmentExpiresAt  *time.Time `json:"enrollment_expires_at,omitempty" gorm:"column:enrollment_expires_at"`
	ProtocolVersion      int32      `json:"protocol_version" gorm:"column:protocol_version;default:0"`
	CapabilitiesJSON     string     `json:"capabilities_json,omitempty" gorm:"column:capabilities_json;type:text;default:''"`
	CapabilityOwner      string     `json:"capability_owner,omitempty" gorm:"column:capability_owner;default:''"`
	CredentialGeneration int64      `json:"credential_generation" gorm:"column:credential_generation;default:0"`
	KeyFingerprint       string     `json:"key_fingerprint,omitempty" gorm:"column:key_fingerprint;default:''"`
	TokenFingerprint     string     `json:"token_fingerprint,omitempty" gorm:"column:token_fingerprint;default:''"`

	LastHeartbeat *time.Time `json:"last_heartbeat" gorm:"column:last_heartbeat"`
	CreatedAt     time.Time  `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt     time.Time  `json:"updated_at" gorm:"autoUpdateTime"`

	// Runtime stats (not persisted to DB)
	AllocatedMemoryMB int64 `json:"allocated_memory_mb" gorm:"-"`
	// AllocatedDiskMB is the disk reserved by servers already placed on this
	// node (configured caps or measured usage, plus backup staging). MaxDiskMB
	// is the node's disk capacity used for admission; 0 means the capacity is
	// unknown, and a disk-reserving request is not admitted there.
	AllocatedDiskMB   int64 `json:"allocated_disk_mb" gorm:"-"`
	MaxDiskMB         int64 `json:"max_disk_mb" gorm:"-"`
	ServerCount       int   `json:"server_count" gorm:"-"`
	RunningCount      int   `json:"running_count" gorm:"-"`
	TotalMemoryMB     int64 `json:"total_memory_mb" gorm:"-"`
	AvailableMemoryMB int64 `json:"available_memory_mb" gorm:"-"`
}

// SameEndpoint reports whether both nodes address the same Docker daemon
// configuration. Generation is compared separately.
func (n *Node) SameEndpoint(other *Node) bool {
	if n == nil || other == nil {
		return false
	}
	return n.Host == other.Host &&
		n.TLSEnabled == other.TLSEnabled &&
		n.TLSSkipVerify == other.TLSSkipVerify &&
		n.TLSCACert == other.TLSCACert &&
		n.TLSCert == other.TLSCert &&
		n.TLSKey == other.TLSKey
}

// StorageInfo returns the node's storage mapping view for node-aware file
// access and world-data paths (ADR 0005).
func (n *Node) StorageInfo() nodestorage.NodeInfo {
	return nodestorage.NodeInfo{
		ID:                    n.ID,
		Name:                  n.Name,
		IsLocal:               n.IsLocal,
		StorageRoot:           n.StorageRoot,
		ControllerStorageRoot: n.ControllerStorageRoot,
		Endpoint:              n.Host,
	}
}
