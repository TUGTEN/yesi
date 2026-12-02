//go:build !linux

package main

import "fmt"

func lockLinuxState(string) (func(), error) { return nil, fmt.Errorf("Linux only") }
