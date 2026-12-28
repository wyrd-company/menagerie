---
menagerie: patch
---

End a backup over SSH whose Git host stops answering. The job now ends at its time limit, and Menagerie stops, also while the connection to the host is made. Before, both waited until the host closed the connection.
