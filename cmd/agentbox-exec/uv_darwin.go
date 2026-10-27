//go:build darwin

package main

import "fmt"

func uvRole(s string) bool       { return false }
func runUV(string, []string) int { return 91 }
func uvStage([]string) int       { fmt.Println("uv listener requires Linux"); return 91 }
