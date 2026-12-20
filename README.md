# ZOAL ATC console

The Go console for an experimental multi-pilot X-Plane ATC system. Native
plugins send ownship telemetry, observations of surrounding traffic and the
words of each push-to-talk turn, transcribed in the cockpit; a scalable console
fleet performs surveillance fusion, explicit controller routing and response
delivery.

> This is not approved ATC software or an operating procedure. Treat every
> generated instruction as a software artifact.

## Current status

This branch is a clean architecture rewrite. `cmd/console` is the sole
executable and the previous gateway/brain/bus/radio/dashboard implementation has
been removed.

Implemented now:

- Seven independent controller modules, all implemented: Delivery, Ground,
  Tower, Departure, Approach, Center and Oceanic.
- A small controller contract and shared runtime with private state, CAS,
  at-least-once input deduplication and durable committed outcomes.
- One Redis consumer-group worker per selected controller role, with stale
  reclaim, poison-message dead letters and ACK-after-publication.
- Versioned internal event envelopes.
- Push-to-talk turns transcribed in the cockpit by the plugin. The console
  receives the words, never the recording: it freezes the radio the pilot keyed
  when the button goes down, gives each completed turn a per-flight ordinal,
  and publishes the transcript as evidence, never as ATC intent. It also sends
  each aircraft the prompt to transcribe with, built from what it knows about
  the flight.
- Role-owned LLM judgement: each implemented role owns its prompt, examples,
  strict JSON parser and confidence gate; model calls are timeout-bounded and
  canonical completions are shared through Redis across console
  retries/instances.
- Conservative participant promotion and deduplication of third-party aircraft
  reported by multiple pilots.
- A read-only operations dashboard showing live Redis event flow and the
  canonical aircraft picture, including connected participants, stale
  participants, observed non-participants and unknown tracks.
- A navdata dataset built from the simulator's own folder, given with
  `-xplane`. Sources are hashed into a content-addressed dataset ID before
  anything is parsed, built once across a fleet under a lease, stored as
  immutable per-airport chunks and activated atomically with the previous
  dataset kept to roll back to. Airport diagrams, runways, taxi graphs, parking
  and published frequencies all come from it; holding positions are derived
  from the runway protected zones, which the file does not state directly.
- Controllers staffed wherever pilots are, with no station file. The positions
  a console works are the ones the simulator publishes for the airport an
  aircraft is at, and the airspace controllers whose boundaries contain it.
- The runway in use, chosen from the airport's own authored flows before falling
  back to the wind, and read by Ground and Tower so a pilot who names no runway
  is not asked for one.
- Weather from the simulator's own reports, which the client was already
  sending and the console was dropping. METAR parsing, per-station observations
  fenced on observation time, and the runway in use chosen from the airport's
  authored flows before falling back to the wind.
- Everything a controller decides that is not a transmission, carried: the
  timers it set for itself, the coordination it addressed to another role, and
  the world changes it watches, all as ordinary controller inputs with event IDs
  stable enough that firing twice is deduplicated rather than doubled.
- A runway authority: compare-and-set on the pavement, taken before a clearance
  is spoken and given back when the aircraft is airborne, has vacated, or never
  heard it, so two consoles cannot clear two aircraft onto one runway.
- A reusable deterministic controller scenario harness and package-boundary
  tests.

All seven controllers are implemented.

Delivery: initial contact and radio check, an IFR clearance built element by
element, a VFR departure, readback validation on the beacon code and the
assigned altitude, bounded reminders, the assigned code checked against the
transponder the aircraft is showing, and a handoff to Ground on the channel the
field publishes. The clearance limit is the destination the pilot identified,
the route is "as filed" because nothing files a flight plan with this console,
the altitude is the one the pilot asked for said against the field's published
transition altitude, and the altimeter is the field's own observation read in
the convention the station published.

Ground: initial contact and radio check, taxi out to a runway and in to a stand,
routes computed over the airport diagram, hold short, readback validation and
correction, runway crossing coordinated with Tower, progressive taxi and
runway-boundary monitoring.

Tower: takeoff and landing clearances with the field's own wind, worded as FAA
JO 7110.65 has them; hold short when the runway is occupied or already given
away, and "continue" for an arrival that cannot be cleared yet; the runway
readback checked as pavement rather than as wording, and a correct one answered
with silence; a go-around for an aircraft on short final to a runway that is not
clear; the runway given back when the aircraft is airborne, has vacated, or
never heard the clearance; and the runway crossing Ground asks for.

Departure: radar identification on check-in, with the position it rests on —
this console has tracked the aircraft since the gate, which is the one FAA
identification method it can honestly satisfy; climbs granted or refused by the
published airspace boundary rather than by a number; traffic advisories from the
fused picture with clock position, distance and altitude; and the handoff to the
centre when the aircraft leaves the terminal area.

Approach: radar identification by checking the pilot's own position report
against the target — a report that does not match identifies nothing; instrument
approach clearances for the procedures the field actually publishes, refused by
naming what it has when it does not publish what was asked for; the visual
approach, cleared when the pilot has the field in sight and the field's own
observation is VFR, issued with "weather not available" when there is no fresh
report, and refused with the weather that refused it; traffic advisories; and
the handoff to Tower. It assigns no descent, because assigning one means knowing
the lowest safe altitude and no minimum vectoring altitude exists in the
simulator's data.

Center: identification from the published airspace boundary — an aircraft that
called the wrong centre is told who owns the sky it is in; levels bounded by
that boundary and by the direction of flight, applied only where true and
magnetic course could not disagree; traffic advisories; and the handoff to
whoever owns the sky next, be that the next centre, the terminal controller it
is descending into, or the oceanic position at the edge of the radar.

Oceanic: the position with no radar. Position reports acknowledged with the next
one asked for, the reported level checked against the level the simulator says
the aircraft is at, levels bounded by the area, and the handoff at its edge. It
never says "radar contact" and issues no traffic advisories, because there is
nothing out there to see with.

No controller separates aircraft: each decides for the one flight it was invoked
for, and separation is a decision about two at once. The runway authority is the
shape of that answer and the only place it exists.

A runway is a shared resource, so it is held through `contract.Runways` rather
than in any controller's private state: surveillance says what is on the
pavement, and the authority says whether it has already been given to somebody,
because the console's own clearance never appears in its own traffic picture.

Language classification in all seven is model-backed, but deterministic
controller code alone resolves what was said against published data and chooses
the radio effect. Invalid, low-confidence or unavailable model judgement
produces a safe say-again from the role that heard it.

No controller gives away what it does not own. Ground has no authority over a
runway, so a crossing is a request to Tower and the aircraft holds short until
Tower answers; Delivery approves no VFR departure, because leaving the ground
needs a runway too. An airport the console has no diagram for gets "stand by"
rather than a route this controller invented, a destination the dataset does not
have gets "unable" rather than a clearance to nowhere, and a runway this console
cannot reserve gets a hold-short rather than a takeoff clearance.

See [docs/design.md](docs/design.md) for the complete architecture and migration
plan, and [docs/architecture/controllers.md](docs/architecture/controllers.md)
for controller package rules.

## Run

The console currently hosts controller workers plus health/inventory HTTP
endpoints.

```sh
make dev
```

`make dev` builds a fresh dashboard into a container, then starts Redis, two
full console replicas, and HAProxy. HAProxy is the only
service published on `127.0.0.1:8765`, so the local plugin and the existing
Cloudflare Tunnel origin do not change. Each WebSocket remains on the replica
that accepted it; reconnects and new aircraft are balanced across healthy
replicas. The X-Plane installation named by `XPLANE` is mounted read-only for
the navdata builder.

The local dashboard is at `http://127.0.0.1:8765/dashboard`. It is open unless
it is given a password: `make dev DASHBOARD_TOKEN=...`. Ctrl-C stops watching
for changes and leaves the stack running.

`make run` remains the single-process, host-native path, and hosts every
component. `make redis` starts only Redis for host-native tests and commands.

Either way the aircraft must transcribe. A plugin that sends audio instead of a
transcript is refused with a reason in `/v1/dead-letters` and a warning in the
log.

```text
GET /healthz
GET /metrics
GET /v1/dead-letters
GET /v1/controllers
GET /dashboard
GET /v1/dashboard/snapshot
GET /v1/dashboard/events   (SSE)
```

Run two whole consoles against the same Redis, splitting the work between them:

```sh
make run-pair
```

Each setting is the flag, else the environment variable, else `config.yaml`,
else the default. The file is named by `-config` or `ZOAL_ATC_CONFIG`, or found
in the working directory or beside the program, and its keys are the variables
without `ZOAL_ATC_`, in lower case. `make standalone` zips a console with one,
for Mac, Windows and Linux computers with neither Docker nor Redis
([guide](deploy/standalone/INSTALL.md)).

| Flag | Environment | Default |
| --- | --- | --- |
| `-addr` | `ZOAL_ATC_ADDR` | `:8765` |
| `-redis` | `ZOAL_ATC_REDIS` | none: Redis runs inside the process and nothing persists |
| `-prefix` | `ZOAL_ATC_PREFIX` | `atc` |
| `-instance` | `ZOAL_ATC_INSTANCE` | generated hostname/PID |
| `-xplane` | `ZOAL_ATC_XPLANE` | `/Users/dzou/X-Plane 12`; required |
| `-scenery` | `ZOAL_ATC_SCENERY` | the global scenery in `-xplane`; the ground's height, without which the published grid minimum is used |
| `-terrain-cache` | `ZOAL_ATC_TERRAIN_CACHE` | `zoal-atc/terrain` in the user's cache folder |
| `-llm-provider` | `ZOAL_ATC_LLM_PROVIDER` | `ollama`; or `codex` or `copilot` |
| `-llm-url` | `ZOAL_ATC_LLM_URL` | `http://192.168.68.54:11434`; Ollama only |
| `-llm-model` | `ZOAL_ATC_LLM_MODEL` | `qwen4:35b-a3b-q4_K_M`; a CLI's own default |
| `-llm-timeout` | `ZOAL_ATC_LLM_TIMEOUT` | `6m` |
| `-log-file` | `ZOAL_ATC_LOG_FILE` | `logs/console.jsonl` |
| `-log-max-mb` | `ZOAL_ATC_LOG_MAX_MB` | `50` |
| `-log-backups` | `ZOAL_ATC_LOG_BACKUPS` | `5` |

The process verifies Redis at startup and exits if shared state or event
delivery is unavailable. With no `-redis` address it runs Redis inside the
process instead, and warns that nothing persists: queued work, controller
state and leases are lost on restart, and no second console can join it. It also verifies that
Ollama is reachable and the configured model is installed. Install the default
model before running it:

```sh
ollama pull qwen4:35b-a3b-q4_K_M
```

Or ask a CLI already logged in on this machine, with `make run
LLM_PROVIDER=codex` or `LLM_PROVIDER=copilot`. The prompts, pilots' words
included, then go to OpenAI or GitHub on that account
([what else differs](docs/development/controllers.md#codex-and-copilot)).

Every component writes INFO-and-above operational records to stdout and
DEBUG-and-above structured JSONL records to the rotating log file. Rotation is
size-based; five 50 MiB backups are retained by default. Console processes that
share one filesystem must use distinct `-log-file` paths, as `make run-pair`
does; `{instance}` in the path is replaced by the instance name, which is how
the compose replicas do it. Under compose the log directory is a host folder
(`LOGS_PATH`, default `./logs`), one `console-<instance>.jsonl` per container,
so a container replaced by `compose --watch` or a restart leaves its log
behind. `make clean` deliberately preserves logs for postmortem debugging.

## Architecture

The target is an event-driven modular monolith: development may run every
component in one binary, while production can scale individual capabilities and
controller roles independently. Components still communicate through Redis
when colocated, so split deployment does not change controller behavior.

```text
native plugins -> gateway -> transcripts / telemetry -> Redis Streams
 (transcribe)                 |                       |
                      turn ordering           surveillance/world
                              +--------> routing <----+
                                           |
                    delivery / ground / tower / departure / ...
                                           |
                          role-owned LLM judgement
                                           |
                              deterministic policy
                                           |
                              committed controller outcome
                                           |
                              station arbiter -> gateway
```

A WebSocket remains process-local. Everything recoverable—facts, controller
state, input deduplication, committed outcomes and inter-component work—lives in
Redis. No audio reaches the console at all: the recording stays in the
aircraft, and only the transcript crosses the socket.

Frequency gates whether a controller may address a flight; it never filters the
surveillance picture. A nearby aircraft remains traffic even when it is not a
participant or is tuned elsewhere.

## Layout

`cmd/console` wires the components together, and each package under `internal`
owns one capability. The package map is in
[docs/development/README.md](docs/development/README.md#package-map), and how
the code is written is in [docs/style.md](docs/style.md).

Controller packages import only `internal/atc/contract`, `internal/atc/readback`
and `internal/atc/answer`. They never import
another controller, Redis, event delivery, transcript or gateway code. Architecture
tests enforce this rule.

## Build and test

```sh
make build
make gate
make test-plugin
```

`make gate` runs formatting checks, `go vet` and all tests under the race
detector. Tests require real Redis because consumer recovery and atomic state
behavior are part of the contract; each test uses an isolated key prefix.

`make test-plugin` is separate because it needs a C++ toolchain and the aircraft
plugin's own source tree: it compiles that plugin's JSON parser and checks what
this console encodes against what actually reads it, rather than against this
repository's description of it.

The dashboard takes a credential: `-dashboard-token`, which a browser presents
as an HTTP basic password and a script as a bearer token. Without one the
console serves it on loopback and nowhere else, because it shows every
transcript, position and clearance the facility can see. The aircraft leg takes
its own token with `-token`, which the shipped plugin already sends as
`Authorization: Bearer` on the upgrade.
