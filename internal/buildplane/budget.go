package buildplane

import (
	"math"
	"sort"
)

// MemoryPerBuild is what one image build may take in the builder (qits-3957):
// 8 GiB. Java: BuildkitSettings.MEMORY_PER_BUILD.
const MemoryPerBuild int64 = 8 * 1024 * 1024 * 1024

// MB is one mebibyte: qits-system counts release memory in these.
const MB int64 = 1024 * 1024

// Budget is what the builder may take and how many builds its gate lets on at
// once (qits-3957). Java: BuildkitSettings.Budget.
type Budget struct {
	MemoryBytes int64
	Width       int
}

// BudgetOf is the builder's budget on a node that offers releaseMemoryMB of
// release memory: the whole figure and as many MemoryPerBuild builds as it
// holds, at least one, capped by concurrentBuilds (0: unset) and the memory at
// that many builds. nil or not positive is qits-2503's builder: the
// operator's width or one, x MemoryPerBuild. Java: BuildkitSettings.budget.
func BudgetOf(concurrentBuilds int, releaseMemoryMB *int) Budget {
	if releaseMemoryMB == nil || *releaseMemoryMB <= 0 {
		width := 1
		if concurrentBuilds > 0 {
			width = concurrentBuilds
		}
		return Budget{MemoryBytes: int64(width) * MemoryPerBuild, Width: width}
	}
	memory := int64(*releaseMemoryMB) * MB
	width := int(max(1, min(int64(math.MaxInt32), memory/MemoryPerBuild)))
	if concurrentBuilds > 0 && concurrentBuilds < width {
		width = concurrentBuilds
		memory = min(memory, int64(width)*MemoryPerBuild)
	}
	return Budget{MemoryBytes: memory, Width: width}
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
