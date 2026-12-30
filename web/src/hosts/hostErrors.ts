export function hostErrorMessage(kind: string): string | undefined {
  switch (kind) {
    case "takeover-waiting":
      return "This host is waiting to join. Check its takeover on the Hosts page.";
    case "takeover-changed":
      return "More names are taken. Read the updated list before confirming.";
    case "unknown-offer":
      return "This host's takeover changed. Read the updated details before confirming.";
    case "workspace-moving":
      return "A move of this workspace has not finished. Try again when it has ended.";
    case "move-switched":
      return "The workspace has already switched hosts, so the move can no longer be cancelled.";
    case "host-unchanged":
      return "The workspace is already on that host.";
    case "unknown-copy":
      return "This folder is no longer listed as a copy. Check the Hosts page for the current list.";
    case "name-taken":
      return "The job stopped because another host has a workspace with that name. This folder stays on its host and its backups have stopped.";
  }
}
