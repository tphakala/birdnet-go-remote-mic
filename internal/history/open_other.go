//go:build !unix

package history

// openFlags has nothing to add here; readFile still checks the opened file.
const openFlags = 0
