package main

func reconcileSessionBeads(req reconcileSessionRequest) int {
	return runSessionReconciler(req)
}

func reconcileSessionBeadsAtPath(req reconcileSessionRequest) int {
	return runSessionReconciler(req)
}
