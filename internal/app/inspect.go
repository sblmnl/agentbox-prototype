package app

import (
	"fmt"
	"strings"
)

// CmdStatus prints what this workspace's box is and what is in force for it:
// backend and isolation tier, mask mode and how much it hides, egress mode and
// how much it allows, and any drift from current configuration. It never
// creates a box.
func (c *Ctx) CmdStatus() error {
	if !c.Store.BoxExists(c.Key) {
		fmt.Printf("workspace: %s\nbox:       none yet (bare `agentbox` creates one)\n", c.Workspace)
		return nil
	}
	meta, err := c.selectBox(false)
	if err != nil {
		return err
	}
	plan, err := c.BuildPlanLenient()
	if err != nil {
		return err
	}

	var drift []string
	if meta.ConfigDigest != c.ConfigDigest() {
		drift = append(drift, "configuration")
	}
	if meta.ImageRef != plan.Image.Ref {
		drift = append(drift, "image")
	}
	if meta.MaskDigest != plan.MaskDigest() {
		drift = append(drift, "mask set")
	}
	if plan.Reselect != "" {
		drift = append(drift, "backend")
	}

	runState := "not created"
	if be, err := c.activeBackend(meta); err == nil {
		if st, err := be.Inspect(plan.ResourceName); err == nil {
			runState = "stopped"
			if st.Running {
				runState = "running"
			}
		}
	}

	maskCount := 0
	if plan.Masks != nil {
		maskCount = len(plan.Masks.Entries)
	}

	fmt.Printf("workspace:   %s\n", c.Workspace)
	fmt.Printf("box:         %s\n", plan.ResourceName)
	fmt.Printf("state:       %s\n", runState)
	fmt.Printf("backend:     %s (tier %s)\n", meta.Backend, meta.Tier)
	fmt.Printf("image:       %s\n", meta.ImageRef)
	fmt.Printf("masking:     %s (%d path(s) hidden)\n", plan.MaskMode, maskCount)
	fmt.Printf("egress:      %s", plan.Policy.Mode)
	if plan.Policy.Mode == "proxy" {
		fmt.Printf(" (%d domain(s) allowed)", len(plan.Policy.Allow))
	}
	fmt.Println()
	fmt.Printf("memory:      %s\n", meta.MemoryLimit)
	if len(drift) > 0 {
		fmt.Printf("drift:       %s (recreate with `agentbox --recreate`)\n", strings.Join(drift, ", "))
	}
	return nil
}
