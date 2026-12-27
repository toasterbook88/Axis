//go:build !linux && !darwin

package main

func updatePeerPID(int) int { return 0 }
