package runner

import (
	"slices"
	"testing"
)

func TestQCR1LegacyReproDirectoryInHarnessSkills(t *testing.T) {
	got, err := prepareSessionSkills(sessionSkillsInput{
		SkillDirectories: []string{
			ContainerQCReprosDir,
			ContainerQCReprosDir + "/skills",
			ContainerDualRootQCReprosDir + "/skills",
			ContainerQCReprosDir + "-other",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		ContainerDualRootQCReprosDir,
		ContainerDualRootQCReprosDir + "/skills",
		ContainerQCReprosDir + "-other",
	}
	if !slices.Equal(got.SkillDirectories, want) {
		t.Fatalf("harness skill directories = %q; want %q", got.SkillDirectories, want)
	}
}
