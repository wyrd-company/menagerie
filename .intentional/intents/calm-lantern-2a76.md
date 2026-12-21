---
menagerie: minor
---

Upgrade to Toha 0.6.0. Menagerie now supports declared template versions, refuses declared-version downgrades, and lets templates use previous answers during upgrades. Toha records the inputs needed to replay earlier renders in line 2 of .toha.json. Once a workspace moves to line 2, Menagerie 0.5.x can no longer read its applied record.
