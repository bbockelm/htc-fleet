//go:build !darwin || !cgo

package main

import "errors"

var errNoMetal = errors.New("this build has no Metal: it needs macOS and cgo")

func gpus() ([]device, error) { return nil, errNoMetal }

func monitor(*options, []device) error { return errNoMetal }
