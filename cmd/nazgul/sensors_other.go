//go:build !linux && !windows && !darwin

package main

import "mordor/internal/model"

func platformInit() {}

func wantDiskIO(name string) bool { return true }

func collectPlatform(s *model.Stats) []model.GPU { return nil }
