# Getting started

## Choose a deployment

Docker is the shortest path to a complete runtime. Local development is useful
when editing Go code or running focused tests. Both paths need network access
to the chat server. Optional weather, time, search, image, and agent features
contact their configured services; running ordinary commands does not require an LLM.

Use a private test room before granting moderation privileges. Do not point
development tests or experiments at a production database.

## Access to the Pastor module

Zenbot's agent loop is the Pastor library, `github.com/ArteomBalanuta/pastor`,
a private GitHub repository that Go fetches as a module. Every build of this
repository needs read access to it, whether or not you enable the agent. Access
is granted by the owner of that repository; without it the module download
fails and nothing compiles.

- **Docker build:** a read-only token in the environment variable
  `PASTOR_READ_TOKEN` of the shell that runs the build.
- **Local Go:** your own git credentials for github.com, for an account that
  can read the repository.

[Development](development.md#private-module-access) has the details, including CI.

## Docker

Prerequisites: Docker Engine/Desktop with BuildKit, Make, a shell, and a
read-only Pastor token.

```sh
cp config.example.toml config.toml
```

Edit the ignored `config.toml` before starting:

- Set `channel` to the room you intend to operate in.
- Set `nick` to the bot nickname and `trip` to its trip-generation secret.
- Set `adminTrips` to the public tripcode(s) allowed to administer the bot.
- Leave `[agent].enabled = false` until ordinary commands work.
- Keep `dbPath = "database/zenbot.db"` for the default mounted storage.

The bot trip secret and a user's public tripcode are not interchangeable.
Never publish the bot's trip secret or model API key.

```sh
# Read the token without echoing it or leaving it in shell history.
read -rs PASTOR_READ_TOKEN && export PASTOR_READ_TOKEN
make build
make run
make logs
```

`make build` hands the token to Docker as a BuildKit secret used only for the
module download; it is not stored in the image, and the running container does
not need it. If the variable is unset, the build fails at `go mod download`.

`make run` recreates the named container, mounts the configuration read-only, and
persists the database outside it. It uses `config.example.toml` if `config.toml`
is absent, but its placeholder identities are not a usable production setup.
Use `make stop` to stop the container without deleting its database.

In the configured room, try `*help`, `*ping`, and `*weather Chisinau`. The example
accepts both `.` and `*`; adjust `cmdPrefixes` to choose your own list (or omit it
to use legacy `cmdPrefix`). Help is sent privately. Server moderation rights
must be granted separately from the bot's configured role lists.

## Local development

Prerequisites:

- Go 1.26 or newer; the module toolchain, Docker, and CI select Go 1.27.1.
  With Go's automatic toolchain selection enabled, Go downloads that toolchain
  when necessary.
- Make for the commands below.
- Git credentials for github.com that can read the private Pastor repository
  (for example an HTTPS credential helper, or SSH with a git `insteadOf` rule
  for github.com). The Makefile sets `GOPRIVATE` for the module; set
  `GOPRIVATE=github.com/ArteomBalanuta/pastor` in your environment for `go`
  commands you run directly, such as the first one below.

SQLite is embedded through `modernc.org/sqlite`; Go downloads it with the other
module dependencies. No database server or separately installed runtime is needed.

```sh
export GOPRIVATE=github.com/ArteomBalanuta/pastor
go mod download
make check
make compile
cp config.example.toml config.toml
# Edit config.toml before starting.
./target/zenbot
```

Do not overwrite an existing local configuration with the copy command. Run the
binary from the repository root: it reads `config.toml` from the working
directory, and the agent loads `resources/agent/` at runtime. The compiled binary
alone is not a complete agent distribution. The SQLite schema and version string,
unlike the prompts, are embedded in the binary.

The application opens the configured SQLite filename directly. Integration tests
use isolated temporary database files, never the production database.

## Enable the agent

Configure the provider base URL, model if required, API-key environment variable,
and creator trip in `[agent]`, then enable it. The client accepts a base URL,
a `/v1` base, or the full `/chat/completions` URL. See the
[OpenRouter setup](configuration.md#openrouter) for a hosted provider example.
A provider must support the tool-calling
contract; a generic text endpoint is insufficient.

For Docker, place only required overrides in an ignored `.env` or supply the
configured API-key variable to `make run`. The application itself does **not**
load `.env` files. Inside a container, `localhost` means the container, not your
host model server. Choose a reachable provider address appropriate to your
deployment; see [configuration](configuration.md).

Test `*l hello` in your test room. Read [agent execution](agent.md) before testing
state-changing commands. Provider calls may incur costs and transmit conversation
context. No live-provider evaluation runs by default in the test suite.

## Upgrading an existing deployment

The current SQLite schema version is 6. A database written by an older build
is upgraded in place the first time this build opens it. The upgrade cannot be
undone and takes no backup of its own, and an older binary refuses the upgraded
file. Run `make backup-db` before starting the new build and read
[SQLite schema upgrades](operations.md#sqlite-schema-upgrades).
