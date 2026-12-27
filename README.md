# Chunkback

> **Made with AI:** Unfortunately, this project was largely made by an AI, Anthropic's Claude Opus 5.6, and not written by hand by a person. I know some people are strongly against that, and I'm sorry if that includes you. I'd rather be open about it.

Chunkback takes a snapshot of a Minecraft Java Edition world every few minutes and stores only what changed. It shows the snapshots on a web map with a time slider, lists what was built or removed, and can put back one area, one player or the whole world.

It is a single program that runs next to the server. It is not a mod or a plugin, and players do not need anything.

![The map with the time slider](docs/map.png)

The same map on a phone: [docs/phone.png](docs/phone.png)

## Before you start

- Only **Java Edition** worlds in the **Anvil** format (`.mca` files). Bedrock Edition does not work.
- **Minecraft 1.16 or newer.** Snapshots, the map and restoring with the server stopped work from 1.16, restoring into a running server from 1.19 (it needs RCON and the `/place template` command). Worlds from before 1.16 can only be looked at and exported.
- Tested on real servers: vanilla 1.16.5, 1.19, 1.21.11 and 26.4.1; Paper 1.21.11 and 26.4.1; Fabric 26.4.1, also with Lithium, C2ME and FerriteCore and with a mod that adds a block and a dimension. The versions in between and other mods were not tried.
- Before 1.20.3 the game cannot be frozen during a restore. If water or lava keeps flowing into the area from outside, some of it can stay behind. Chunkback says so.
- **It does not replace a copy on another machine.** See [Copies elsewhere](#copies-elsewhere).

## Quick start with Docker

[compose.yaml](compose.yaml) runs [itzg/minecraft-server](https://github.com/itzg/docker-minecraft-server) with Chunkback next to it. In a clone of this repository:

```sh
mkdir -p data backups
echo "RCON_PASSWORD=$(openssl rand -hex 16)" > .env
docker compose up -d
```

If you are root, or your user id is not 1000, run `sudo chown 1000:1000 backups` before the last line. Setting `EULA: "TRUE"` in that file means that you accept the [Minecraft EULA](https://aka.ms/MinecraftEULA).

The map is on <http://127.0.0.1:8427>, on this machine only. Other commands run inside the container:

```sh
docker compose exec chunkback chunkback list
docker compose exec chunkback chunkback snapshot -m "before the big build"
```

To restore the whole world, stop only the Minecraft server:

```sh
docker compose stop mc
docker compose exec chunkback chunkback restore world 3h
docker compose start mc
```

If you already have a server, copy the `chunkback` service into your own file. Keep these points in mind:

- `user:` has to be the user that owns the world: 1000 unless you changed `UID` and `GID`. Both `data` and `backups` have to be writable for it. If they are not, the log says `mkdir /repo/packs: permission denied`.
- Mount the same host folder into both containers, and all of `/data`, not only the world. Restoring a world renames its folder. Chunkback also sees through the lock on `session.lock` whether the server runs, and that works between containers only if both use the same folder on the same Linux host.
- On Docker Desktop and on network folders that lock may not be visible (this was not tested). Chunkback then also counts a server that answers on RCON as running. If neither works, it cannot know: **stop the server yourself before you restore.**
- Set `RCON_PASSWORD` yourself, as above. Without it, the image makes up a new one at every start.

## Quick start without Docker

Get the program: either a file from the releases page, checked against `SHA256SUMS`, or build it with Go 1.26 or newer:

```sh
go build -o ~/.local/bin/chunkback .
```

To restore while the server runs, enable RCON in `server.properties`, then restart the server. Do not open port 25575 to the internet, because RCON is not encrypted.

```properties
enable-rcon=true
rcon.password=something-long
```

Then, in the server's folder and as the user that runs the server:

```sh
chunkback init world
chunkback snapshot
chunkback run
```

`init` writes `chunkback.toml` and makes the repository in `chunkback-repo`, next to the world. To keep it on another disk, name the folder: `chunkback init world /mnt/disk/chunkback-repo`. `run` takes a snapshot every 10 minutes and serves the map on <http://127.0.0.1:8427>. It reads the settings once, so restart it after a change to `chunkback.toml` or to RCON.

To start it with the machine, see [contrib/chunkback.service](contrib/chunkback.service) (systemd) or [docs/windows.md](docs/windows.md).

## The map

- **Time.** Move the bar, step with the arrows or press play. A click on the date tells more about that snapshot and lets you name it or keep it for good. The camera button takes one now.
- **Changes** lists the places where something was built or removed in the last hour, day, week or longer.
- **Area.** Drag over the map after *Select area*, or type two corners. You see when that place changed, can watch a timelapse of it and put it back.
- **Players** shows what each player carried at that moment, and can give it back.
- **Go to coordinates** (or <kbd>G</kbd> while the map has the focus) takes `120 -340`, `120 64 -340` or what <kbd>F3</kbd>+<kbd>C</kbd> copies in the game.
- The address of the page holds the place, dimension, moment and selected area, so you can bookmark it or send it to somebody who can open your map.

If a scheduled snapshot fails, a red box on the map says why until one works again.

## Restoring

Every restore takes a snapshot first and prints its id, so you can undo it by restoring that one. The map has an Undo button after a restore.

```sh
chunkback restore area 3h overworld 100 -40 160 20
chunkback restore area "2026-12-24 18:00" nether 0 0 64 64 -y 30:90
chunkback restore player 1d Alex
chunkback restore world 2d
```

The numbers are block coordinates of two corners: x1 z1 x2 z2. A time means the last snapshot at or before it.

### An area

How this works depends on whether the server is running. Chunkback finds out by itself.

| | Server running (RCON) | Server stopped |
|---|---|---|
| Who writes the world | The server, on Chunkback's command | Chunkback, into the region files |
| What is replaced | Exactly the box, with `-y low:high` also a height range | Whole chunks (16 by 16 blocks) that touch the box, at full height |
| Blocks, contents of chests, signs | yes | yes |
| Item frames, paintings, armor stands, displays | Missing, emptied, changed or moved ones are put back. Ones added since stay, and so does one that was moved out of the box, which is reported | yes |
| **Mobs, animals, villagers, dropped items, minecarts, boats** | **no** | yes |
| Biomes | no | yes |
| Size limit | 1024 chunks at a time | none |

While the server runs, Chunkback keeps the chunks loaded while it works. If water, lava or fire is involved, it also freezes game time with `/tick freeze` until it is done, on versions that have that command. Afterwards it reads the area back and tells you if blocks or decorations still differ. If Chunkback itself is killed half way, the game may stay frozen: the next snapshot or restore, which includes starting `chunkback run`, sets that right and says in the log which area may be half restored.

Both ways leave a chunk alone if the snapshot does not have it. Neither takes items away from players: if somebody emptied a chest and you restore the chest, the items exist twice.

### A player

This gives back inventory, armour and experience. With `-everything` it also restores position, health, the ender chest and everything else in the player's file. The player has to be offline. The server may run, but then RCON is needed to check that.

### The whole world

The server has to be stopped. The current world is not deleted: its folder is renamed to `world.before-restore-<date>`. You need room for a second copy of the world. Files that `exclude` kept out of the snapshot are only in the old folder afterwards.

A snapshot from a newer version of Minecraft than the current world is refused, because the older server could not load it. If the server is already the newer version, for example when you undo a restore from before an update, add `-newer`.

To look at an old state without touching anything, write it to a new folder:

```sh
chunkback export 1w old-world
```

## Commands

| | |
|---|---|
| `init <world> [repo]` | make a repository and write `chunkback.toml` |
| `run` | take snapshots on schedule, remove old ones, serve the map |
| `snapshot [-m label] [-pin] [-full]` | take a snapshot now. `-full` reads every chunk instead of only those that the region files mark as changed |
| `list [-v]` | list snapshots. `-v` adds the problems they met |
| `changes [from] [to]` | what was built or removed between two moments, by default in the last day |
| `restore area`, `restore player`, `restore world` | see above |
| `export <when> <folder>` | write the world as it was to a new folder |
| `repair [-n]` | replace damaged chunks with their last good version, with the server stopped. `-n` only lists them. Both take a snapshot first |
| `pin <id> [label]`, `unpin <id>` | never remove a snapshot, or allow it again |
| `prune [-n]` | remove old snapshots now. `-n` only lists them |
| `verify` | read back everything in the repository and check it. Ends with an error if anything is damaged |
| `version` | |

`<when>` is a snapshot id, `latest`, an age (`90m`, `3h`, `2d`, `1w`) or a local time (`"2026-12-24 18:00"`, `2026-12-24` for the end of that day, `18:00`). Ids are in UTC.

Commands look for `chunkback.toml` in the current folder. Use `chunkback -c path/to/chunkback.toml list` or the variable `CHUNKBACK_CONFIG` for another place. They can be used while `chunkback run` is running.

## Settings

Each setting can be in `chunkback.toml`, in an environment variable, or both; the variable wins. Relative paths in the file are relative to the file.

| `chunkback.toml` | Variable | Default | |
|---|---|---|---|
| `world` | `CHUNKBACK_WORLD` | | the world's folder, with `level.dat` in it |
| `repo` | `CHUNKBACK_REPO` | | where snapshots are stored |
| `every` | `CHUNKBACK_EVERY` | `"10m"` | time between snapshots, at least `1m`. `run` skips a snapshot if nothing changed |
| `listen` | `CHUNKBACK_LISTEN` | `"127.0.0.1:8427"` | address of the map |
| `password` | `CHUNKBACK_PASSWORD` | none | password for the map |
| `allow_restore` | `CHUNKBACK_ALLOW_RESTORE` | `false` | let the map restore areas and players, and name and pin snapshots |
| `hosts` | `CHUNKBACK_HOSTS` | `[]` | names under which the map may be opened, see below |
| `exclude` | `CHUNKBACK_EXCLUDE` | `[]` | files and folders in the world to leave out, such as `["*.bak", "some-mod/cache"]`. A pattern without `/` matches the name in any folder |
| `workers` | | half of the processor cores | how many region files to read at once |
| `rcon.mode` | `CHUNKBACK_RCON` | `"auto"` | `auto`: use RCON if there is an address and a password. `on`: refuse to start without them. `off` |
| `rcon.address` | `CHUNKBACK_RCON_ADDRESS` | `server.properties` | such as `mc:25575` |
| `rcon.password` | `CHUNKBACK_RCON_PASSWORD` | `server.properties` | |
| `rcon.password_file` | `CHUNKBACK_RCON_PASSWORD_FILE` | | file with the password in it |
| `keep.all` | `CHUNKBACK_KEEP_ALL` | `"2d"` | see below |
| `keep.hourly` | `CHUNKBACK_KEEP_HOURLY` | `"14d"` | |
| `keep.daily` | `CHUNKBACK_KEEP_DAILY` | `"180d"` | |
| `keep.weekly` | `CHUNKBACK_KEEP_WEEKLY` | `"forever"` | |

In the file, `rcon.address` means `address` under `[rcon]`, and `keep.all` means `all` under `[keep]`. Lists in variables are separated by commas. `server.properties` is read from the folder that holds the world.

### How long snapshots are kept

With the defaults, every snapshot stays for 2 days. Older ones thin out to one an hour until they are 14 days old, one a day until 180 days, and then one a week for ever. The values are ages, so each has to be at least as long as the one before.

A break of more than 7 days between two snapshots counts as 7 days, so a wrong clock or a server that was off for the summer does not cost you the history. Snapshots can then stay longer than the settings say.

The newest snapshot and pinned ones are never removed. `chunkback run` cleans up every 6 hours. If you only use `chunkback snapshot`, for example from cron, run `chunkback prune` now and then.

## Who can see the map

The map shows bases, player positions and what was built, so treat it as private.

- It listens on `127.0.0.1` only, unless you change `listen`. It has no HTTPS of its own.
- `password` protects it. After 10 wrong passwords in a minute, nobody can log in until the minute is over. A login lasts 30 days or until Chunkback restarts.
- Everybody who can open the map can also take a snapshot, unless `listen` is open to other machines without a password. Restoring, naming and pinning are off until you set `allow_restore = true`. With that, and `listen` open to other machines, Chunkback refuses to start without a password. Restoring the whole world is only possible on the command line.
- It answers only to `localhost`, IP addresses, names ending in `.ts.net` and the names in `hosts`. That keeps other web sites from reaching it through your browser. Behind a reverse proxy, add the proxy's name to `hosts`.

To reach it from other devices, leave `listen` as it is and put something with HTTPS in front of it. With [Tailscale](https://tailscale.com/kb/1312/serve) that is `tailscale serve --bg 8427`. Everyone in your tailnet that may reach the machine can then open the map, so set a password first, above all if `allow_restore` is on.

`chunkback.toml` can hold passwords. `init` makes it readable for you only.

## How this differs from a plain backup

A plain backup is a full copy of the world folder. Chunkback stores each version of a chunk once, so a snapshot costs about as much as what changed since the last one. That is why it can take one every 10 minutes and why you can go back to one area, instead of everything.

While the server runs, Chunkback asks it to save first and then reads the files without stopping it. It checks each chunk it reads and tries again if the server was just writing it. A chunk that stays unreadable keeps its last good version in the snapshot and is reported. Without RCON, a snapshot has what the server last wrote to disk, which can be some minutes old.

For scale, one test world of 5.9 GB in 400 region files, on 4 cores of a 2.1 GHz Xeon that was busy with other work: the first snapshot of 300 region files took about 6 minutes, a snapshot with nothing changed 1 second, one with 316 changed chunks 2.3 seconds, `verify` 44 seconds. Memory use stayed below 450 MB.

If something in the repository is damaged, `verify` says what and which snapshots it affects. Everything else stays usable, and the next snapshot stores again what was lost if the world still has it.

Not included: anything outside the world folder, such as `server.properties`, plugins and mods. Symbolic links inside it are followed; after a restore of the whole world they are real folders.

### Copies elsewhere

The repository is usually on the same disk as the world. If the disk dies, or somebody deletes the folder, both are gone. Copy the repository to another machine regularly, and check the copy. Stop `chunkback run` while copying, so that nothing changes in the middle:

```sh
rsync -a --delete chunkback-repo/ /mnt/other/chunkback-repo/
CHUNKBACK_REPO=/mnt/other/chunkback-repo chunkback verify
```

To get a world out of such a copy on a new machine, no `chunkback.toml` is needed:

```sh
CHUNKBACK_WORLD=none CHUNKBACK_REPO=/mnt/other/chunkback-repo chunkback export latest world
```

## Development

```sh
go test ./...
go test -tags server ./internal/engine -run Server -server-jar server.jar -java /path/to/java
scripts/build.sh
```

The second line runs the tests against a real server. `-server-files folder` copies a folder into the server first, for example with mods. `TestServerMod` needs Fabric and the small mod in `internal/engine/testdata/mod`. The third builds Linux, Windows and macOS programs into `dist/`. The macOS ones have only been compiled, never run.

[MIT license](LICENSE)
