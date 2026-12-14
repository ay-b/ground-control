package hub

import (
	"context"
	"fmt"
	"strings"
)

// HaulClean is the first step of a haul-out: it frees space on the old host with the plan of `bridge docker clean`, cut down to
// unused images and the unused build cache. It never lists a container, a volume, an image a container uses, the artifact store, the
// deployer image or the haul helper image. It returns the line for the log, or "" when the hub has no Docker admin (nothing done).
func (h *Hub) HaulClean(ctx context.Context) (string, error) {
	d := h.dockerAdmin()
	if d == nil {
		return "", nil
	}
	plan, err := d.buildPlan(ctx)
	if err != nil {
		return "", err
	}
	plan.Items = haulCleanItems(plan.Items)
	free := h.freeSpace
	before, berr := d.totals(ctx, free)
	if len(plan.Items) > 0 {
		d.run(ctx, plan, free)
	}
	after, aerr := d.totals(ctx, free)
	if berr != nil || aerr != nil {
		return "cleaned what the plan listed; the size freed could not be read", nil
	}
	cache := max(before.cacheBytes-after.cacheBytes, 0)
	imgs := max(before.imageBytes-after.imageBytes, 0)
	return fmt.Sprintf("freed %.1f GiB: build cache %s, images %s", float64(cache+imgs)/(1<<30), size(cache), size(imgs)), nil
}

// haulCleanItems keeps the images and the build cache of a plan, and drops the haul helper image: the helper copies with it.
func haulCleanItems(items []cleanItem) []cleanItem {
	var out []cleanItem
	for _, it := range items {
		if it.Kind != "image" && it.Kind != "cache" {
			continue
		}
		haul := false
		for _, r := range it.Refs {
			if repo, _ := repoTag(r); strings.HasSuffix(repo, "-haul") {
				haul = true
			}
		}
		if !haul {
			out = append(out, it)
		}
	}
	return out
}
