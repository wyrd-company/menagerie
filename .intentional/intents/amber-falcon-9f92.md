---
menagerie: patch
---

A workspace whose `devcontainer.json` gives `--security-opt seccomp=<file>` in `runArgs` starts: Menagerie now sends Docker the profile's JSON, as `docker run` does, instead of its path, which Docker refused when the container started. Menagerie runs on devcontainer-builder 0.3.1.
