# Where a job checks the workspace root

The workspace root can go away while a job waits, as when its disk is unmounted. An empty folder is at its path then, and it can also come back. A job therefore holds the root open that it began in, and does there what it does itself. What it has others do, Docker for example, happens at the path. So the job asks for its place again after each wait: before it goes on, and before it records anything of what they made. While it runs, the path is also looked at twice a second. Once it has led elsewhere, each check fails, also when the root is back.

`TestTheRootCanGoAtEachWait` reads the two tables below. It fails when an operation waits for something that they do not have. For each wait of each operation, it has the root go away for good, and until the next wait. The job must fail with the kind `workspace-root-unreadable`, must begin no change after that wait, must name what is left in the other folder, and must succeed when it is asked for again with the root back. Nothing that the data have of a workspace goes.

## The waits

A wait that begins a change begins one outside the workspace folder, or has others write in it.

| Wait | Begins a change | Where the root is checked after it |
| --- | --- | --- |
| its turn | no | The job opens the root and refuses one that is not the host's. |
| a person answers | no | Before the answer goes to the template service. The root may go and come back meanwhile, because nobody works. |
| the template service compares versions | no | Before anything is written. It is asked only while the version last applied to the workspace is not known. |
| the template service begins the interview | no | Before its first question is shown. |
| the template service takes the answer | no | Before its next question is shown, or the step after the interview. |
| the template service begins to write | yes | When it has written. Each hook's container is checked right before it starts, after its image has come. |
| the template service has written | no | Before the applied record is read, and before the commit. |
| the backup repository | yes | Before the next step. The push itself is from the repository that is held open, so it can only be the workspace's. |
| the controller's record | yes | Not checked. It is the last step of a move, and stands whatever happens after it. |
| Docker shows the container | no | Before the next step that changes something. |
| Docker lists the containers | no | Before the branch is written into the folder, and before it is decided that a folder of a taken name goes. |
| Docker checks the host | no | Before the key is issued. |
| Docker begins to build | yes | Before the folders of bind mounts are made, before `initializeCommand` runs, and when Docker has built. |
| Docker has built | no | Before the container is created. Docker is also asked whether it has the definition that Menagerie read. |
| Docker creates the container | yes | Before its ID is used. |
| Docker begins to start the container | yes | However the start ends: with a container that runs, with a command in it that failed, or cancelled. |
| Docker has started the container | no | Before the feature lockfile is written. When the root went, what this start has started is stopped again, because it can have the other folder. A container that ran before goes on. |
| Docker stops the container | yes | Before the backup, and before the job ends. |
| Docker removes the container | yes | Before the next container of the workspace, and before the key is revoked. |
| a container begins to empty the folder | yes | When it has emptied it. |
| a container has emptied the folder | no | Before the data say that nothing is left, and before the empty folder is removed. |
| Xolotl issues the key | yes | Before the name is bound. |
| Xolotl revokes the key | yes | Before the next key, and before the folder is emptied. |
| Wyrwood shows its policies | no | Before the name is bound. |
| Wyrwood shows the binding | no | Before the name is bound, and before the next step of the start. |
| Wyrwood binds the name | yes | Before the next step of the start. |
| Wyrwood removes the binding | yes | Before the next name or key, and before the containers are removed. |

## The operations

*provisions* and *brings up* stand for the waits in their own rows.

| Operation | Its waits, in their order |
| --- | --- |
| *provisions* | Docker shows the container; Docker shows the container; Docker checks the host; Xolotl issues the key; Wyrwood shows its policies; Wyrwood shows the binding; Wyrwood shows the binding |
| *brings up* | Docker begins to build; Docker has built; Docker creates the container; Docker shows the container; Wyrwood shows the binding; Docker begins to start the container; Docker has started the container; Wyrwood shows the binding |
| start | its turn; Docker shows the container; *provisions*; *brings up* |
| start, anew | its turn; *provisions*; *brings up* |
| start, plain | its turn; Docker begins to build; Docker has built; Docker begins to start the container; Docker has started the container; Wyrwood shows its policies |
| start, no longer declared | its turn; Docker shows the container; Docker begins to build; Docker has built; Docker begins to start the container; Docker has started the container; Wyrwood removes the binding; Xolotl revokes the key; Wyrwood shows its policies |
| start, of an unfinished create | its turn; Docker shows the container; *provisions*; the backup repository; the backup repository; the backup repository; Docker begins to build; Docker has built; Docker creates the container; Docker shows the container; Docker begins to start the container; Docker has started the container; Wyrwood shows the binding |
| stop | its turn; Docker stops the container |
| rebuild | its turn; *provisions*; *brings up* |
| rebuild, plain | its turn; Docker begins to build; Docker has built; Docker begins to start the container; Docker has started the container; Wyrwood shows its policies |
| create | its turn; the template service begins the interview; a person answers; the template service takes the answer; the template service begins to write; the template service has written; Docker shows the container; Docker shows the container; Docker checks the host; Xolotl issues the key; Wyrwood shows its policies; Wyrwood shows the binding; Wyrwood shows its policies; Wyrwood binds the name; Wyrwood shows the binding; Wyrwood shows the binding; the backup repository; the backup repository; *brings up* |
| upgrade | its turn; the backup repository; the template service begins the interview; a person answers; the template service takes the answer; the template service begins to write; the template service has written; the backup repository; *provisions*; *brings up* |
| upgrade, of an unknown version | its turn; the template service compares versions; the backup repository; the template service begins the interview; a person answers; the template service takes the answer; the template service begins to write; the template service has written; the backup repository; *provisions*; *brings up* |
| apply-branch | its turn; the backup repository; the backup repository; Docker shows the container; Docker stops the container; Docker lists the containers; the backup repository; *provisions*; *brings up* |
| apply-branch, of an unknown version | its turn; the backup repository; the backup repository; the template service compares versions; Docker shows the container; Docker stops the container; Docker lists the containers; the backup repository; *provisions*; *brings up* |
| apply-policies | its turn; Wyrwood shows its policies; Wyrwood shows the binding; Wyrwood shows its policies; Wyrwood binds the name; Wyrwood shows the binding |
| commit | its turn; the backup repository |
| commit, by the host | its turn; the backup repository |
| delete | its turn; Docker stops the container; the backup repository; Wyrwood removes the binding; Docker removes the container; Xolotl revokes the key; a container begins to empty the folder; a container has emptied the folder |
| delete, of a folder that is gone | its turn; Wyrwood removes the binding; Docker removes the container; Xolotl revokes the key |
| remove-copy | its turn; Docker lists the containers; Wyrwood removes the binding; Docker removes the container; a container begins to empty the folder; a container has emptied the folder |
| move-backup | its turn; the backup repository; the backup repository; the backup repository; the backup repository; the backup repository; the controller's record |

## Outside jobs

| Who | Its waits | Where the root is checked after them |
| --- | --- | --- |
| The look that lists the root, every two seconds | the root itself, the data | Each name and the identity of the root come from one opened folder, which must be the host's. |
| The look at one workspace, and with it each report to the controller | the data, the root, Docker, Wyrwood | A folder is recorded as there or as gone only together with the identity of the root that it was looked for in, in the transaction that compares that with the host's. |
| A command that starts a job | the job before it | The command is refused while the root cannot be used, and the job opens the root anew when its turn comes. |
| Commits by the schedule and by the workspace socket | the job before it | They are jobs, *commit, by the host* above. |
| An answer, and a cancellation, of an interview | none of their own | The job checks before it takes the answer. A cancellation writes nothing. |
| The imports of a first start | each read of a definition or an applied record, the data | After each read, and once more before each transaction ends, the path must lead to the same folder as when the import began. Otherwise the start fails with nothing of it stored, and the next one imports again. |

## What proves an absence

"Cannot be read" never counts as "is not there". All of these are read in the folder that the job holds open, or between two checks of it.

| What is not there | What proves it | What rests on it |
| --- | --- | --- |
| A workspace's folder | It is not in the one opened root that is the host's. | The data end the workspace. A delete skips the backup and the removal. |
| The host's root in a folder | It is not the folder that the data know, which is the last good one or the one from which a first start took the workspaces, and no known workspace in it has `.git/HEAD` as a regular file. Docker makes folders for missing bind mounts, never files. | Nothing is concluded from it and no job runs. |
| A declaration in the definition | The definition was read whole, and has no `customizations.menagerie`. One that is missing or cannot be read fails the job with the reader's error. | A start unbinds the names and revokes the keys that the workspace no longer declares. |
| The mounts of a Compose project | Nothing. A project that does not load may still need a file that `initializeCommand` makes. | The check of the host leaves its mounts out, and Docker decides. Nothing is unbound or revoked. |
| The applied record, before a delete | The file is not there. Any other error fails the delete before it removes something. | The delete makes no backup. |
| The applied record, elsewhere | Nothing. It is reported as not known. | The controller keeps the applied version that it has. |
| The repository, after a delete that stopped | The folder is the one in which that delete began, before and after the look, and `.git` is not in it. | The repeated delete makes no second backup, and a start is refused. |
| The mark of an unfinished create | The file is not there, or `.git` is no folder. Any other error fails the start or the push. | A push replaces the branch without keeping a deleted workspace's. |
| The branch's commit | The repository was read, and has no such reference. | The first commit is made. |
| A workspace in a folder of a taken name | The controller's data have the name with another host's workspace, looked up right before the command is sent. This host's data have the folder, no assignment of the name and no offer that waits, in the transaction that stores that the folder goes. The folder is the one that was there when the command was taken, by its device and inode, and no other one of the name had begun to go. | A `remove-copy` removes the folder without a backup. |
| A name or key that the host holds | A row of the agent's data. A file of an earlier release that cannot be read stops the first start. | A delete removes only what is held. |

## What no check covers

- Docker makes the missing source of a bind mount that was given with `-v` or in a Compose file's short form, when it starts a container and when it starts one again by itself, as after a reboot. It refuses a source that is missing for a mount given with `--mount`, which the workspace folder of a single container is. The folders that Docker made are in whatever is at the path, and Menagerie takes no such root for the host's.
- A container that Docker started that way keeps the folder it got until it is started again, also when the root is back.
- What Docker, the template service or a hook writes between two checks goes where the path leads. The job then fails and names the folder.
- A root that goes and comes back within half a second is seen only when a check falls into that time.
- In a workspace whose `.git` is a file that names a repository elsewhere, Git works by that path.
- Docker is asked for the definition only when the runner's image is there. The console says so otherwise.
