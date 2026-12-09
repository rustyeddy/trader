//go:build !unix

package store

import (
	"errors"
	"os"
)

var errNoFlock = errors.New("store: file locks need a unix system")

func tryFlock(*os.File) error { return errNoFlock }

func unflock(*os.File) error { return nil }
