package matrix

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"gotest.tools/gotestsum/testjson"
	"gotest.tools/v3/assert"
	"gotest.tools/v3/fs"
)

func testEvent(action, pkg string, at time.Time, elapsed float64) testjson.TestEvent {
	return testjson.TestEvent{
		Time:    at,
		Action:  testjson.Action(action),
		Package: pkg,
		Elapsed: elapsed,
	}
}

func partitionsOf(buckets []bucket) map[string]int {
	partitions := make(map[string]int)
	for i, b := range buckets {
		for _, pkg := range b.Packages {
			partitions[pkg] = i
		}
	}
	return partitions
}

func assertEachPackageOnce(t *testing.T, buckets []bucket, packages []string) {
	t.Helper()
	seen := make(map[string]int)
	for _, b := range buckets {
		for _, pkg := range b.Packages {
			seen[pkg]++
		}
	}
	for _, pkg := range packages {
		assert.Equal(t, seen[pkg], 1, "package %q should appear exactly once", pkg)
	}
	assert.Equal(t, len(seen), len(cleanPackageList(packages)))
}

func TestPlacePackages_GroupStaysTogether(t *testing.T) {
	ms := time.Millisecond
	timing := map[string]time.Duration{
		"a": 4 * time.Second,
		"b": 3 * time.Second,
		"c": 2 * time.Second,
		"d": time.Second,
		"e": 500 * ms,
	}
	packages := []string{"a", "b", "c", "d", "e"}
	groups := []PackageGroup{{Name: "ab", Packages: []string{"a", "b"}}}

	buckets, err := placePackages(timing, packages, groups, nil, 2, 0)
	assert.NilError(t, err)
	assertEachPackageOnce(t, buckets, packages)

	partitions := partitionsOf(buckets)
	assert.Equal(t, partitions["a"], partitions["b"],
		"A and B are grouped and must be in the same partition")
	assert.Equal(t, partitions["a"], 0)
	assert.Equal(t, partitions["c"], 1)
}

func TestPlacePackages_GroupHasNoEligiblePartition(t *testing.T) {
	timing := map[string]time.Duration{
		"a": time.Second,
		"b": time.Second,
	}
	groups := []PackageGroup{{Name: "db", Packages: []string{"a", "b"}, Tier: 2}}

	_, err := placePackages(timing, []string{"a", "b"}, groups, []int{1, 1}, 2, 0)
	assert.ErrorContains(t, err, "db")
	assert.ErrorContains(t, err, "resource tier 2")

	var conflict *ConflictError
	assert.Assert(t, errors.As(err, &conflict))
	assert.Equal(t, len(conflict.Conflicts), 1)
	assert.Equal(t, conflict.Conflicts[0].Group, "db")
	assert.Equal(t, conflict.Conflicts[0].RequiredTier, 2)
	assert.DeepEqual(t, conflict.Conflicts[0].PartitionTiers, []int{1, 1})
}

func TestPlacePackages_GroupTierRespected(t *testing.T) {
	ms := time.Millisecond
	timing := map[string]time.Duration{
		"big":   5 * time.Second,
		"a":     2 * time.Second,
		"b":     2 * time.Second,
		"small": 100 * ms,
	}
	packages := []string{"big", "a", "b", "small"}
	groups := []PackageGroup{{Name: "db", Packages: []string{"a", "b"}, Tier: 1}}

	buckets, err := placePackages(timing, packages, groups, []int{2, 1}, 2, 0)
	assert.NilError(t, err)
	assertEachPackageOnce(t, buckets, packages)

	partitions := partitionsOf(buckets)
	assert.Equal(t, partitions["a"], 1)
	assert.Equal(t, partitions["b"], 1)
	assert.Equal(t, buckets[1].Tier, 1)
}

func TestPlacePackages_UnknownPackageUsesDeterministicEstimate(t *testing.T) {
	timing := map[string]time.Duration{
		"a": 2 * time.Second,
		"b": 4 * time.Second,
	}
	packages := []string{"a", "b", "new1", "new2"}

	est := estimateDuration(packages, timing)
	assert.Equal(t, est, 2*time.Second)

	first, err := placePackages(timing, packages, nil, nil, 2, est)
	assert.NilError(t, err)
	second, err := placePackages(timing, packages, nil, nil, 2, est)
	assert.NilError(t, err)
	assert.DeepEqual(t, first, second)
	assertEachPackageOnce(t, first, packages)
}

func TestPlacePackages_DuplicatePackagesRunOnce(t *testing.T) {
	timing := map[string]time.Duration{"a": time.Second, "b": time.Second}
	buckets, err := placePackages(timing, []string{"a", "a", "b", "a"}, nil, nil, 2, 0)
	assert.NilError(t, err)
	assertEachPackageOnce(t, buckets, []string{"a", "b"})
}

func TestPlacePackages_GroupPackageMissingFromList(t *testing.T) {
	timing := map[string]time.Duration{"a": time.Second, "b": time.Second}
	groups := []PackageGroup{{Name: "ab", Packages: []string{"a", "missing"}}}
	buckets, err := placePackages(timing, []string{"a", "b"}, groups, nil, 2, 0)
	assert.NilError(t, err)
	assertEachPackageOnce(t, buckets, []string{"a", "b"})
	assert.Equal(t, partitionsOf(buckets)["a"], partitionsOf(buckets)["a"])
}

func TestBuildPackageGroups(t *testing.T) {
	groups, err := buildPackageGroups(
		[]string{"db=pkg/a,pkg/b", "pkg/c,pkg/d"},
		[]string{"db=2"},
		nil)
	assert.NilError(t, err)
	assert.DeepEqual(t, groups, []PackageGroup{
		{Name: "db", Packages: []string{"pkg/a", "pkg/b"}, Tier: 2},
		{Name: "group-2", Packages: []string{"pkg/c", "pkg/d"}},
	})
}

func TestBuildPackageGroups_Errors(t *testing.T) {
	testCases := []struct {
		name      string
		specs     []string
		tierSpecs []string
		expect    string
	}{
		{
			name:   "package in two groups",
			specs:  []string{"one=a,b", "two=b,c"},
			expect: "listed in multiple package groups",
		},
		{
			name:      "tier for unknown group",
			specs:     []string{"one=a,b"},
			tierSpecs: []string{"missing=2"},
			expect:    `no package group named "missing"`,
		},
		{
			name:      "invalid tier",
			specs:     []string{"one=a,b"},
			tierSpecs: []string{"one=x"},
			expect:    "non-negative integer",
		},
		{
			name:   "empty group",
			specs:  []string{"one="},
			expect: "lists no packages",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildPackageGroups(tc.specs, tc.tierSpecs, nil)
			assert.ErrorContains(t, err, tc.expect)
		})
	}
}

func TestParsePartitionTiers(t *testing.T) {
	tiers, err := parsePartitionTiers("2,1,0", 3)
	assert.NilError(t, err)
	assert.DeepEqual(t, tiers, []int{2, 1, 0})

	_, err = parsePartitionTiers("1,0", 3)
	assert.ErrorContains(t, err, "one value per partition")

	_, err = parsePartitionTiers("1,-1,0", 3)
	assert.ErrorContains(t, err, "non-negative integer")
}

func TestRun_WithGroups(t *testing.T) {
	events := func(t *testing.T) string {
		t.Helper()
		var buf bytes.Buffer
		encoder := json.NewEncoder(&buf)
		for _, i := range []int{0, 1, 2} {
			elapsed := time.Duration(i+1) * 2 * time.Second
			end := time.Now().Add(-5 * time.Second)
			start := end.Add(-elapsed)
			assert.NilError(t, encoder.Encode(testEvent("run", "pkg"+strconv.Itoa(i), start, 0)))
			assert.NilError(t, encoder.Encode(testEvent("pass", "pkg"+strconv.Itoa(i), end, elapsed.Seconds())))
		}
		return buf.String()
	}

	dir := fs.NewDir(t, "timing-files", fs.WithFile("report1.log", events(t)))
	stdout := new(bytes.Buffer)
	opts := options{
		numPartitions:      2,
		timingFilesPattern: dir.Join("*.log"),
		groupSpecs:         []string{"db=pkg0,pkg1"},
		groupTierSpecs:     []string{"db=2"},
		partitionTiers:     "2,1",
		stdout:             stdout,
		stdin:              strings.NewReader("pkg0\npkg1\npkg2"),
	}
	err := run(opts)
	assert.NilError(t, err)

	var output matrix
	assert.NilError(t, json.Unmarshal(stdout.Bytes(), &output))
	assert.Equal(t, len(output.Include), 2)

	placement := make(map[string]int)
	for _, p := range output.Include {
		for _, pkg := range strings.Fields(p.Packages) {
			placement[pkg] = p.ID
		}
	}
	assert.Equal(t, placement["pkg0"], placement["pkg1"])
	assert.Equal(t, placement["pkg0"], 0, "the group requires tier 2, so it must be on partition 0")
	assert.Equal(t, output.Include[0].Tier, 2)
	assert.Equal(t, output.Include[1].Tier, 1)
}

func TestRun_GroupConflict(t *testing.T) {
	dir := fs.NewDir(t, "timing-files", fs.WithFile("report1.log", ""))
	stdout := new(bytes.Buffer)
	opts := options{
		numPartitions:      2,
		timingFilesPattern: dir.Join("*.log"),
		groupSpecs:         []string{"db=pkg0,pkg1"},
		groupTierSpecs:     []string{"db=3"},
		partitionTiers:     "1,1",
		stdout:             stdout,
		stdin:              strings.NewReader("pkg0\npkg1"),
	}
	err := run(opts)
	assert.ErrorContains(t, err, "db")
	assert.ErrorContains(t, err, "resource tier 3")
	assert.Equal(t, stdout.Len(), 0, "no matrix should be written on a conflict")
}

func TestRun_GroupsFile(t *testing.T) {
	dir := fs.NewDir(t, "matrix",
		fs.WithFile("groups.json", `{
  "partitionTiers": [1, 2],
  "groups": [
    {"name": "db", "tier": 2, "packages": ["pkg0", "pkg1"]}
  ]
}`),
		fs.WithFile("report.log", ""),
	)
	stdout := new(bytes.Buffer)
	opts := options{
		numPartitions:      2,
		timingFilesPattern: dir.Join("*.log"),
		groupsFile:         dir.Join("groups.json"),
		stdout:             stdout,
		stdin:              strings.NewReader("pkg0\npkg1\npkg2"),
	}
	err := run(opts)
	assert.NilError(t, err)

	var output matrix
	assert.NilError(t, json.Unmarshal(stdout.Bytes(), &output))
	placement := make(map[string]int)
	for _, p := range output.Include {
		for _, pkg := range strings.Fields(p.Packages) {
			placement[pkg] = p.ID
		}
	}
	assert.Equal(t, placement["pkg0"], placement["pkg1"])
	assert.Equal(t, placement["pkg0"], 1, "the group requires tier 2, so it must be on partition 1")
}
