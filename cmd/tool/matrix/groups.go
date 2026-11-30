package matrix

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"gotest.tools/gotestsum/internal/log"
)

// PackageGroup is a set of packages that must always be placed in the same
// partition. Packages in a group often share process-level state (a database,
// a temp directory, a container), so running them in different partitions
// would be incorrect.
//
// Tier is the minimum resource tier required by the group. A tier of zero
// means the group has no requirement and may run in any partition.
type PackageGroup struct {
	Name     string
	Packages []string
	Tier     int
}

// GroupsConfig is the JSON schema accepted by --groups-file.
//
// PartitionTiers lists one resource tier per partition, in partition order.
// A partition can only run package groups whose tier is less than or equal to
// its own tier. When PartitionTiers is empty every partition has a tier of 0.
type GroupsConfig struct {
	PartitionTiers []int         `json:"partitionTiers"`
	Groups         []GroupConfig `json:"groups"`
}

// GroupConfig is a single group in a GroupsConfig.
type GroupConfig struct {
	Name     string   `json:"name"`
	Tier     int      `json:"tier"`
	Packages []string `json:"packages"`
}

// GroupConflict describes a package group that cannot be placed because no
// partition satisfies the resource tier required by the group.
type GroupConflict struct {
	Group          string
	RequiredTier   int
	Packages       []string
	PartitionTiers []int
}

// ConflictError is returned when one or more package groups cannot be placed
// on any partition. Each conflict names the group, its required tier, and the
// tiers that are available.
type ConflictError struct {
	Conflicts []GroupConflict
}

func (e *ConflictError) Error() string {
	var b strings.Builder
	b.WriteString("cannot place package groups:")
	for _, c := range e.Conflicts {
		fmt.Fprintf(&b, "\n  group %q (packages: %s) requires resource tier %d, but ",
			c.Group, strings.Join(c.Packages, " "), c.RequiredTier)
		if len(c.PartitionTiers) == 0 {
			b.WriteString("no partition tiers were configured")
			continue
		}
		fmt.Fprintf(&b, "the highest partition tier is %d (partition tiers: %v)",
			maxTier(c.PartitionTiers), c.PartitionTiers)
	}
	return b.String()
}

func maxTier(tiers []int) int {
	var max int
	for i, tier := range tiers {
		if i == 0 || tier > max {
			max = tier
		}
	}
	return max
}

// resolveGroups builds the package groups and partition tiers from the command
// line flags and the optional groups file.
func resolveGroups(opts options) ([]PackageGroup, []int, error) {
	cfg, err := loadGroupsConfig(opts.groupsFile)
	if err != nil {
		return nil, nil, err
	}

	groups, err := buildPackageGroups(opts.groupSpecs, opts.groupTierSpecs, groupsFromConfig(cfg))
	if err != nil {
		return nil, nil, err
	}

	switch {
	case strings.TrimSpace(opts.partitionTiers) != "":
		tiers, err := parsePartitionTiers(opts.partitionTiers, opts.numPartitions)
		if err != nil {
			return nil, nil, err
		}
		return groups, tiers, nil
	case len(cfg.PartitionTiers) > 0:
		if err := validatePartitionTiers(cfg.PartitionTiers, opts.numPartitions); err != nil {
			return nil, nil, err
		}
		return groups, cfg.PartitionTiers, nil
	default:
		return groups, nil, nil
	}
}

func loadGroupsConfig(path string) (GroupsConfig, error) {
	var cfg GroupsConfig
	if path == "" {
		return cfg, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("failed to read --groups-file: %v", err)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("failed to parse --groups-file %v: %v", path, err)
	}
	return cfg, nil
}

func groupsFromConfig(cfg GroupsConfig) []PackageGroup {
	groups := make([]PackageGroup, 0, len(cfg.Groups))
	for _, g := range cfg.Groups {
		groups = append(groups, PackageGroup{
			Name:     g.Name,
			Packages: cleanPackageList(g.Packages),
			Tier:     g.Tier,
		})
	}
	return groups
}

// buildPackageGroups combines the groups from the groups file with the groups
// from the command line flags, applies --group-tier overrides, and validates
// the result.
func buildPackageGroups(specs, tierSpecs []string, fromFile []PackageGroup) ([]PackageGroup, error) {
	groups := make([]PackageGroup, 0, len(fromFile)+len(specs))
	for _, g := range fromFile {
		g.Packages = cleanPackageList(g.Packages)
		groups = append(groups, g)
	}
	for i, spec := range specs {
		parsed, err := parseGroupSpec(spec, i)
		if err != nil {
			return nil, err
		}
		groups = append(groups, parsed...)
	}

	if err := applyGroupTiers(groups, tierSpecs); err != nil {
		return nil, err
	}
	if err := validateGroups(groups); err != nil {
		return nil, err
	}
	return groups, nil
}

func applyGroupTiers(groups []PackageGroup, tierSpecs []string) error {
	index := make(map[string]int, len(groups))
	for i := range groups {
		index[groups[i].Name] = i
	}
	seen := make(map[string]bool, len(tierSpecs))
	for _, spec := range tierSpecs {
		name, raw, err := parseNamedValue(spec, "--group-tier")
		if err != nil {
			return err
		}
		i, ok := index[name]
		if !ok {
			return fmt.Errorf("--group-tier: no package group named %q", name)
		}
		if seen[name] {
			return fmt.Errorf("--group-tier: duplicate tier for package group %q", name)
		}
		tier, err := parseTier(raw)
		if err != nil {
			return fmt.Errorf("--group-tier: invalid tier for package group %q: %v", name, err)
		}
		groups[i].Tier = tier
		seen[name] = true
	}
	return nil
}

func validateGroups(groups []PackageGroup) error {
	names := make(map[string]bool, len(groups))
	members := make(map[string]string)
	for _, group := range groups {
		if group.Name == "" {
			return fmt.Errorf("package group has no name")
		}
		if names[group.Name] {
			return fmt.Errorf("duplicate package group name %q", group.Name)
		}
		names[group.Name] = true
		if group.Tier < 0 {
			return fmt.Errorf("package group %q has a negative resource tier: %d", group.Name, group.Tier)
		}
		if len(group.Packages) == 0 {
			return fmt.Errorf("package group %q has no packages", group.Name)
		}
		for _, pkg := range group.Packages {
			if other, ok := members[pkg]; ok {
				return fmt.Errorf("package %q is listed in multiple package groups (%q and %q)",
					pkg, other, group.Name)
			}
			members[pkg] = group.Name
		}
	}
	return nil
}

// parseGroupSpec parses one --group value. The expected form is
// NAME=PKG1,PKG2. Multiple groups may be separated by a semicolon. When the
// name is omitted (no "=") a deterministic name is assigned from the position
// of the group.
func parseGroupSpec(spec string, index int) ([]PackageGroup, error) {
	parts := strings.Split(spec, ";")
	groups := make([]PackageGroup, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, list, ok := strings.Cut(part, "=")
		if !ok {
			packages := cleanPackageList(strings.Split(part, ","))
			if len(packages) == 0 {
				return nil, fmt.Errorf("--group %q lists no packages", part)
			}
			groups = append(groups, PackageGroup{
				Name:     fmt.Sprintf("group-%d", index+len(groups)+1),
				Packages: packages,
			})
			continue
		}

		name = strings.TrimSpace(name)
		if name == "" {
			return nil, fmt.Errorf("--group %q is missing a name; expected NAME=PKG1,PKG2", part)
		}
		packages := cleanPackageList(strings.Split(list, ","))
		if len(packages) == 0 {
			return nil, fmt.Errorf("--group %q lists no packages", part)
		}
		groups = append(groups, PackageGroup{Name: name, Packages: packages})
	}
	if len(groups) == 0 {
		return nil, fmt.Errorf("--group %q lists no packages", spec)
	}
	return groups, nil
}

func parseNamedValue(spec, flag string) (string, string, error) {
	name, value, ok := strings.Cut(spec, "=")
	if !ok {
		return "", "", fmt.Errorf("%s: invalid value %q: expected NAME=VALUE", flag, spec)
	}
	name = strings.TrimSpace(name)
	value = strings.TrimSpace(value)
	if name == "" || value == "" {
		return "", "", fmt.Errorf("%s: invalid value %q: expected NAME=VALUE", flag, spec)
	}
	return name, value, nil
}

func parseTier(raw string) (int, error) {
	tier, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || tier < 0 {
		return 0, fmt.Errorf("%q must be a non-negative integer", raw)
	}
	return tier, nil
}

func parsePartitionTiers(raw string, n uint) ([]int, error) {
	parts := strings.Split(raw, ",")
	tiers := make([]int, len(parts))
	for i, part := range parts {
		tier, err := parseTier(part)
		if err != nil {
			return nil, fmt.Errorf("--partition-tiers: invalid value at index %d: %v", i, err)
		}
		tiers[i] = tier
	}
	if err := validatePartitionTiers(tiers, n); err != nil {
		return nil, err
	}
	return tiers, nil
}

func validatePartitionTiers(tiers []int, n uint) error {
	if len(tiers) != int(n) {
		return fmt.Errorf("--partition-tiers must contain one value per partition (%d), got %d", n, len(tiers))
	}
	for i, tier := range tiers {
		if tier < 0 {
			return fmt.Errorf("--partition-tiers: invalid value at index %d: %d must be a non-negative integer", i, tier)
		}
	}
	return nil
}

// cleanPackageList trims package names, removes empty entries, and removes
// duplicates while preserving the order of first appearance.
func cleanPackageList(packages []string) []string {
	cleaned := make([]string, 0, len(packages))
	seen := make(map[string]bool, len(packages))
	for _, pkg := range packages {
		pkg = strings.TrimSpace(pkg)
		if pkg == "" || seen[pkg] {
			continue
		}
		seen[pkg] = true
		cleaned = append(cleaned, pkg)
	}
	return cleaned
}

type placementUnit struct {
	name     string
	packages []string
	total    time.Duration
	tier     int
}

type partitionState struct {
	bucket
	tier int
}

// placePackages assigns package groups and standalone packages to partitions.
// A group is placed as a single unit so all of its members run in the same
// partition. Units are placed largest first into the lightest partition that
// satisfies their resource tier.
//
// Every package in packages is placed exactly once. Package names that appear
// more than once are placed a single time.
func placePackages(
	timing map[string]time.Duration,
	packages []string,
	groups []PackageGroup,
	partitionTiers []int,
	n uint,
	fallback time.Duration,
) ([]bucket, error) {
	packages = cleanPackageList(packages)
	valid := make(map[string]bool, len(packages))
	for _, pkg := range packages {
		valid[pkg] = true
	}

	units := make([]placementUnit, 0, len(groups)+len(packages))
	grouped := make(map[string]bool, len(packages))
	for _, group := range groups {
		members := make([]string, 0, len(group.Packages))
		for _, pkg := range group.Packages {
			if !valid[pkg] {
				log.Warnf("package group %q: ignoring package %q, it is not in the package list",
					group.Name, pkg)
				continue
			}
			members = append(members, pkg)
			grouped[pkg] = true
		}
		if len(members) == 0 {
			log.Warnf("package group %q: no packages from the group are in the package list", group.Name)
			continue
		}
		units = append(units, placementUnit{
			name:     group.Name,
			packages: members,
			total:    sumTiming(members, timing, fallback),
			tier:     group.Tier,
		})
	}
	for _, pkg := range packages {
		if grouped[pkg] {
			continue
		}
		units = append(units, placementUnit{
			name:     pkg,
			packages: []string{pkg},
			total:    timingEstimate(pkg, timing, fallback),
		})
	}

	// Large units are placed first. Ties are broken by tier and name so the
	// output is deterministic for a given input.
	sort.Slice(units, func(i, j int) bool {
		a, b := units[i], units[j]
		switch {
		case a.total != b.total:
			return a.total > b.total
		case a.tier != b.tier:
			return a.tier > b.tier
		default:
			return a.name < b.name
		}
	})

	partitions := make([]partitionState, n)
	for i := range partitions {
		if i < len(partitionTiers) {
			partitions[i].tier = partitionTiers[i]
		}
	}

	var conflicts []GroupConflict
	for _, unit := range units {
		i := minEligiblePartition(partitions, unit.tier)
		if i < 0 {
			conflicts = append(conflicts, GroupConflict{
				Group:          unit.name,
				RequiredTier:   unit.tier,
				Packages:       unit.packages,
				PartitionTiers: append([]int(nil), partitionTiers...),
			})
			continue
		}
		partitions[i].Total += unit.total
		partitions[i].Packages = append(partitions[i].Packages, unit.packages...)
		log.Debugf("adding %v (%v) to partition %v with total %v",
			unit.name, unit.total, i, partitions[i].Total)
	}
	if len(conflicts) > 0 {
		return nil, &ConflictError{Conflicts: conflicts}
	}

	buckets := make([]bucket, len(partitions))
	for i, partition := range partitions {
		partition.bucket.Tier = partition.tier
		buckets[i] = partition.bucket
	}
	return buckets, nil
}

func timingEstimate(pkg string, timing map[string]time.Duration, fallback time.Duration) time.Duration {
	if elapsed, ok := timing[pkg]; ok {
		return elapsed
	}
	return fallback
}

func sumTiming(packages []string, timing map[string]time.Duration, fallback time.Duration) time.Duration {
	var total time.Duration
	for _, pkg := range packages {
		total += timingEstimate(pkg, timing, fallback)
	}
	return total
}

// estimateDuration returns a deterministic estimate to use for packages that
// have no timing history. It is the median of the positive durations of the
// packages in the list, or zero when no package has history.
func estimateDuration(packages []string, timing map[string]time.Duration) time.Duration {
	durations := make([]time.Duration, 0, len(packages))
	for _, pkg := range packages {
		if elapsed := timing[pkg]; elapsed > 0 {
			durations = append(durations, elapsed)
		}
	}
	if len(durations) == 0 {
		return 0
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	return durations[(len(durations)-1)/2]
}

// minEligiblePartition returns the index of the lightest partition that
// satisfies the required resource tier, or -1 if there is no such partition.
// Ties are broken by the number of packages, then by the lowest partition ID,
// so the result is deterministic.
func minEligiblePartition(partitions []partitionState, requiredTier int) int {
	best := -1
	for i := range partitions {
		if partitions[i].tier < requiredTier {
			continue
		}
		switch {
		case best < 0,
			partitions[i].Total < partitions[best].Total,
			partitions[i].Total == partitions[best].Total &&
				len(partitions[i].Packages) < len(partitions[best].Packages):
			best = i
		}
	}
	return best
}
