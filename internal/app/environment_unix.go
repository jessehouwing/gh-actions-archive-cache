//go:build !windows

package app

import "errors"

var persistRegistry = func(scope string, values map[string]string, dry bool) error {
	return errors.New("Windows environment registry is unavailable on this platform")
}
