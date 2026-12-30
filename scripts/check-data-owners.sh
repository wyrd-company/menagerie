#!/bin/sh
# ---
# relationships:
#   references: controller-and-agents
# ---
# The controller and the agent each have a database that no code of the other reaches. This
# fails when a package under backend/internal depends on both sides' data, or on that of the
# side it is not of, itself or through another package. Tests can compose both sides. A new
# package is of neither side until it is named here.
set -eu
cd "$(dirname "$0")/../backend"

go list -f '{{.ImportPath}} {{join .Deps " "}}' ./internal/... | awk '
BEGIN {
	base = "github.com/wyrd-company/menagerie/backend/internal/"
	# Who can depend on the data of the controller, and on that of the agent.
	split("api backuprepos controller registry store", of); for (i in of) controller[of[i]] = 1
	split("agent agentstore commits moves provisioning workflows workspacesocket", of); for (i in of) agent[of[i]] = 1
	# The first start divides the database of an earlier release, and a test connects both.
	split("firststart controller/controllertest", of); for (i in of) controller[of[i]] = agent[of[i]] = 1
}
{
	name = substr($1, length(base) + 1)
	seen[name] = 1
	for (i = 2; i <= NF; i++) {
		if ($i == base "store" && !(name in controller)) wrong(name, "store", "controller")
		if ($i == base "agentstore" && !(name in agent)) wrong(name, "agentstore", "agent")
	}
}
function wrong(name, data, side) {
	printf "backend/internal/%s depends on backend/internal/%s, which only the %s has\n", name, data, side
	failed = 1
}
END {
	if (!("store" in seen) || !("agentstore" in seen)) { print "the packages were not listed"; failed = 1 }
	exit failed
}'
