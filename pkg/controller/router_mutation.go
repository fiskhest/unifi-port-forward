package controller

import "sync"

// routerMutationMu serializes router mutations across controllers so a
// conflict check and its following write cannot interleave with another
// controller's port-forward or NAT change.
var routerMutationMu sync.Mutex

func lockRouterMutations() func() {
	routerMutationMu.Lock()
	return routerMutationMu.Unlock
}
