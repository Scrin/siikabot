//go:build !race

package calculate

// MemoryLimited says whether a child limits its memory. The race detector needs far more memory than a child may
// have, so a build with it, which only tests are, doesn't limit it.
const MemoryLimited = true
