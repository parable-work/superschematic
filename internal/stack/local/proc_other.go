//go:build !unix

package local

import "os"

// tryLock takes no lock where flock is missing: a job's runs from stack
// dev and stack run are not kept apart there.
func tryLock(*os.File) (bool, error) { return true, nil }
