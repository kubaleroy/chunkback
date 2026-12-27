# Chunkback on Windows

The automatic tests pass on Windows, but with made-up worlds: it has not been tried next to a real Minecraft server there yet. Try it on a copy of your world first.

1. Put `chunkback-windows-amd64.exe` into the server's folder and rename it to `chunkback.exe`.
2. In a terminal in that folder: `.\chunkback.exe init world`, then `.\chunkback.exe snapshot`.

## Start it with the machine

In Task Scheduler, choose **Create Task** (not "Create Basic Task") and set:

- **General**: a name such as `Chunkback`, the user that runs the server, and "Run whether user is logged on or not".
- **Triggers**: "At startup".
- **Actions**: "Start a program". Program: the full path of `chunkback.exe`. Arguments: `run`. Start in: the server's folder, without quotes. Without "Start in", Chunkback does not find `chunkback.toml`.
- **Conditions**: clear "Start the task only if the computer is on AC power" on a laptop.
- **Settings**: clear "Stop the task if it runs longer than". Set "If the task is already running" to "Do not start a new instance".

A task has no window, so its messages are lost, including those about failed snapshots. To keep a log, use `cmd.exe` as the program and `/c chunkback.exe run >> chunkback.log 2>&1` as the arguments.

Ending the task stops Chunkback at once, without waiting. Do not do that during a restore.

## Paths

In `chunkback.toml`, write paths with `/`, with double backslashes, or in single quotes: `world = 'D:\server\world'`.
