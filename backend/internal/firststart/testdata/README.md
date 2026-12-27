# Databases that Menagerie 0.6.2 wrote

The division of an earlier release's database is tested on these, because code that is built today cannot show what that release left. Both have schema version 8. They hold generated names and keys only.

- `0.6.2-running` is from a run of the image of tag `0.6.2` in its own acceptance rig (`web/test/integrated/acceptance.sh`: `up`, `fixture` and `test`), against real Wyrwood 0.7.1 and Xolotl 0.9.0. The browser story made its workspaces, templates, policies and backups. The container was then killed, so its write-ahead log is part of it, and the two files were copied from `/var/lib/menagerie/state`.
- `0.6.2-states` was written by a program built from tag `0.6.2` with that tag's `backend/internal/store` alone. It has each state that a workspace can be stopped in and that a healthy run does not leave: a create that waits for its interview, a folder that a delete began to remove, a workspace without a folder that still holds a name and a key, a name and a key that wait for their removal, a failed apply, a selection that waits for Wyrwood, a name without a Wyrwood agent, a template that no check has reached and a removed backup repository.
