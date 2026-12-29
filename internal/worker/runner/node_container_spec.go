package runner

import (
	"path/filepath"
	"strings"

	"github.com/lonegunmanb/sofa/nib/brand"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	nibsandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
)

const (
	SofaContainerRoot = "/.sofa"

	NodeWorkRole    = "work"
	NodeQCRole      = "qc"
	NodeExpert1Role = "expert1"
	NodeExpert2Role = "expert2"

	ContainerExpert1PluginPort = 19501
	ContainerExpert2PluginPort = 19502

	NodeWorkToolIPCDir    = sandboxruntime.ContainerToolIPCDir + "/" + NodeWorkRole
	NodeQCToolIPCDir      = sandboxruntime.ContainerToolIPCDir + "/" + NodeQCRole
	NodeExpert1ToolIPCDir = sandboxruntime.ContainerToolIPCDir + "/" + NodeExpert1Role
	NodeExpert2ToolIPCDir = sandboxruntime.ContainerToolIPCDir + "/" + NodeExpert2Role
)

// SofaNodeContainerSpec describes the sofa-specific role trees of a single long-lived node
// container. It is translated into the domain-neutral ManagedContainerSpec by
// BuildManagedContainerSpec.
type SofaNodeContainerSpec struct {
	Sandbox                nibsandboxspec.SandboxConfig
	HostOS                 string
	ContainerName          string
	HostWorkspaceDir       string
	WorkingDir             string
	WritablePaths          []string
	BundleDir              string
	ImportsDir             string
	ArtifactsDir           string
	WorkToolsDir           string
	QCToolsDir             string
	WorkSkillsDir          string
	QCSkillsDir            string
	WorkSessionStoreDir    string
	QCSessionStoreDir      string
	WorkHarnessDir         string
	QCHarnessDir           string
	PluginSocketDir        string
	PreviousEpochDir       string
	WorkToolIPCDir         string
	QCToolIPCDir           string
	QCReprosDir            string
	PublishPluginPort      bool
	Entrypoint             string
	NestingStorageVolume   string
	NestingEnv             map[string]string
	AllocatedDevices       []model.AllocatedDevice
	LLMProxySocketPath     string
	LLMProxyToken          string
	LLMProxyUpstreamHost   string
	Expert1HarnessDir      string
	Expert1SkillsDir       string
	Expert1ToolsDir        string
	Expert1SessionStoreDir string
	Expert1ToolIPCDir      string
	Expert2HarnessDir      string
	Expert2SkillsDir       string
	Expert2ToolsDir        string
	Expert2SessionStoreDir string
	Expert2ToolIPCDir      string
	ExtraPluginPorts       []int
	SofaRORootDir          string
	SofaRWRootDir          string
}

type roleMountEntry struct {
	role   string
	source string
}

// canConsolidateRoleGroup reports whether all non-empty entries in a role group (at least 2) are
// direct sibling directories under one shared parent whose basenames equal their role names.
func canConsolidateRoleGroup(entries []roleMountEntry) (string, bool) {
	parent := ""
	count := 0
	for _, entry := range entries {
		src := strings.TrimSpace(entry.source)
		if src == "" {
			continue
		}
		cleaned := filepath.Clean(src)
		if filepath.Base(cleaned) != entry.role {
			return "", false
		}
		dir := filepath.Dir(cleaned)
		if dir == "." || dir == cleaned {
			return "", false
		}
		if parent == "" {
			parent = dir
		} else if dir != parent {
			return "", false
		}
		count++
	}
	return parent, count >= 2
}

// BuildSofaNodeContainerMounts renders the role bind mounts of a shared sofa node container,
// consolidating sibling skills/tools/tool-ipc role directories so the nerdctl/mounts label stays
// within the 4096-byte budget.
func BuildSofaNodeContainerMounts(spec SofaNodeContainerSpec) []sandboxruntime.BindMount {
	skillsParent, consolidateSkills := canConsolidateRoleGroup([]roleMountEntry{
		{NodeWorkRole, spec.WorkSkillsDir},
		{NodeQCRole, spec.QCSkillsDir},
		{NodeExpert1Role, spec.Expert1SkillsDir},
		{NodeExpert2Role, spec.Expert2SkillsDir},
	})
	toolsParent, consolidateTools := canConsolidateRoleGroup([]roleMountEntry{
		{NodeWorkRole, spec.WorkToolsDir},
		{NodeQCRole, spec.QCToolsDir},
		{NodeExpert1Role, spec.Expert1ToolsDir},
		{NodeExpert2Role, spec.Expert2ToolsDir},
	})
	ipcParent, consolidateIPC := canConsolidateRoleGroup([]roleMountEntry{
		{NodeWorkRole, spec.WorkToolIPCDir},
		{NodeQCRole, spec.QCToolIPCDir},
		{NodeExpert1Role, spec.Expert1ToolIPCDir},
		{NodeExpert2Role, spec.Expert2ToolIPCDir},
	})

	mounts := make([]sandboxruntime.BindMount, 0, 20)
	add := func(source, target string, readOnly bool) {
		if strings.TrimSpace(source) == "" {
			return
		}
		mounts = append(mounts, sandboxruntime.BindMount{Source: source, Target: target, ReadOnly: readOnly})
	}

	add(spec.WorkHarnessDir, sandboxruntime.ContainerHarnessDir+"/"+NodeWorkRole, true)
	add(spec.QCHarnessDir, sandboxruntime.ContainerHarnessDir+"/"+NodeQCRole, true)
	if consolidateSkills {
		add(skillsParent, sandboxruntime.ContainerSkillsDir, true)
	} else {
		add(spec.WorkSkillsDir, sandboxruntime.ContainerSkillsDir+"/"+NodeWorkRole, true)
		add(spec.QCSkillsDir, sandboxruntime.ContainerSkillsDir+"/"+NodeQCRole, true)
	}
	if consolidateTools {
		add(toolsParent, sandboxruntime.ContainerToolsDir, true)
	} else {
		add(spec.WorkToolsDir, sandboxruntime.ContainerToolsDir+"/"+NodeWorkRole, true)
		add(spec.QCToolsDir, sandboxruntime.ContainerToolsDir+"/"+NodeQCRole, true)
	}
	add(spec.WorkSessionStoreDir, sandboxruntime.ContainerSessionStoreDir+"/"+NodeWorkRole, false)
	add(spec.QCSessionStoreDir, sandboxruntime.ContainerSessionStoreDir+"/"+NodeQCRole, false)
	if consolidateIPC {
		add(ipcParent, sandboxruntime.ContainerToolIPCDir, false)
	} else {
		add(spec.WorkToolIPCDir, NodeWorkToolIPCDir, false)
		add(spec.QCToolIPCDir, NodeQCToolIPCDir, false)
	}
	add(spec.Expert1HarnessDir, sandboxruntime.ContainerHarnessDir+"/"+NodeExpert1Role, true)
	if !consolidateSkills {
		add(spec.Expert1SkillsDir, sandboxruntime.ContainerSkillsDir+"/"+NodeExpert1Role, true)
	}
	if !consolidateTools {
		add(spec.Expert1ToolsDir, sandboxruntime.ContainerToolsDir+"/"+NodeExpert1Role, true)
	}
	add(spec.Expert1SessionStoreDir, sandboxruntime.ContainerSessionStoreDir+"/"+NodeExpert1Role, false)
	if !consolidateIPC {
		add(spec.Expert1ToolIPCDir, NodeExpert1ToolIPCDir, false)
	}
	add(spec.Expert2HarnessDir, sandboxruntime.ContainerHarnessDir+"/"+NodeExpert2Role, true)
	if !consolidateSkills {
		add(spec.Expert2SkillsDir, sandboxruntime.ContainerSkillsDir+"/"+NodeExpert2Role, true)
	}
	if !consolidateTools {
		add(spec.Expert2ToolsDir, sandboxruntime.ContainerToolsDir+"/"+NodeExpert2Role, true)
	}
	add(spec.Expert2SessionStoreDir, sandboxruntime.ContainerSessionStoreDir+"/"+NodeExpert2Role, false)
	if !consolidateIPC {
		add(spec.Expert2ToolIPCDir, NodeExpert2ToolIPCDir, false)
	}
	return mounts
}

// BuildManagedContainerSpec translates sofa's role-specific container description into the
// domain-neutral runtime spec. In dual-root mode the two security-domain roots replace the
// legacy per-subtree system mounts while the deduplicated harness slots remain separate.
func BuildManagedContainerSpec(s SofaNodeContainerSpec) sandboxruntime.ManagedContainerSpec {
	spec := sandboxruntime.ManagedContainerSpec{
		Brand:                brand.DefaultSofa(),
		ContainerName:        s.ContainerName,
		Sandbox:              s.Sandbox,
		HostOS:               s.HostOS,
		HostWorkspaceDir:     s.HostWorkspaceDir,
		WorkingDir:           s.WorkingDir,
		Entrypoint:           s.Entrypoint,
		WritablePaths:        s.WritablePaths,
		ContainerRoot:        brand.DefaultSofa().ContainerRootDir,
		PluginSocketDir:      s.PluginSocketDir,
		ExtraPluginPorts:     append([]int(nil), s.ExtraPluginPorts...),
		PublishPluginPort:    s.PublishPluginPort,
		LLMProxySocketPath:   s.LLMProxySocketPath,
		LLMProxyToken:        s.LLMProxyToken,
		LLMProxyUpstreamHost: s.LLMProxyUpstreamHost,
		NestingStorageVolume: s.NestingStorageVolume,
		NestingEnv:           s.NestingEnv,
		AllocatedDevices:     s.AllocatedDevices,
	}
	hasRO := strings.TrimSpace(s.SofaRORootDir) != ""
	hasRW := strings.TrimSpace(s.SofaRWRootDir) != ""
	if hasRO || hasRW {
		spec.DualRootLayout = true
		spec.SystemMounts = dualRootSystemMounts(s)
		if hasRO && hasRW {
			spec.RoleMounts = dualRootHarnessMounts(s)
			spec.PluginSocketDir = ""
			spec.ExtraSymlinks = sofaDualRootExtraSymlinks()
		} else {
			spec.RoleMounts = BuildSofaNodeContainerMounts(s)
		}
		return spec
	}
	spec.SystemMounts = sofaSystemMounts(s)
	spec.RoleMounts = BuildSofaNodeContainerMounts(s)
	return spec
}

func sofaSystemMounts(s SofaNodeContainerSpec) []sandboxruntime.BindMount {
	mounts := make([]sandboxruntime.BindMount, 0, 5)
	add := func(source, target string, readOnly bool) {
		if strings.TrimSpace(source) == "" {
			return
		}
		mounts = append(mounts, sandboxruntime.BindMount{Source: source, Target: target, ReadOnly: readOnly})
	}
	add(s.BundleDir, "/.sofa/bundle", true)
	add(s.ImportsDir, "/.sofa/imports", true)
	add(s.ArtifactsDir, "/.sofa/artifacts", false)
	add(s.PreviousEpochDir, "/.sofa/prev_epoch", true)
	add(s.QCReprosDir, ContainerQCReprosDir, false)
	return mounts
}

// sofaNodeContainerMountOptions declares sofa's role and qc-repros mounts to nib's generic
// node-container budget estimator. nib derives the per-role target paths from RoleMountRoot.
func sofaNodeContainerMountOptions(qcReprosDir string) nibsandboxspec.NodeContainerMountOptions {
	opts := nibsandboxspec.NodeContainerMountOptions{
		RoleNames:     []string{NodeWorkRole, NodeQCRole},
		RoleMountRoot: brand.DefaultSofa().ContainerRootDir,
	}
	if strings.TrimSpace(qcReprosDir) != "" {
		opts.ExtraMounts = []nibsandboxspec.MountDescriptor{{
			Source: qcReprosDir,
			Target: ContainerQCReprosDir,
		}}
	}
	return opts
}

// sofaDualRootExtraSymlinks declares sofa's legacy compatibility aliases under /.sofa. nib renders
// them generically from ExtraSymlinks; the qc-repros target is reached through the writable root.
func sofaDualRootExtraSymlinks() map[string]string {
	return map[string]string{
		"artifacts":  "rw/artifacts",
		"imports":    "ro/imports",
		"bundle":     "ro/bundle",
		"qc-repros":  "rw/qc-repros",
		"prev_epoch": "ro/prev_epoch",
	}
}

func dualRootSystemMounts(s SofaNodeContainerSpec) []sandboxruntime.BindMount {
	mounts := make([]sandboxruntime.BindMount, 0, 2)
	if strings.TrimSpace(s.SofaRORootDir) != "" {
		mounts = append(mounts, sandboxruntime.BindMount{
			Source:   s.SofaRORootDir,
			Target:   sandboxruntime.ContainerNibRORoot,
			ReadOnly: true,
		})
	}
	if strings.TrimSpace(s.SofaRWRootDir) != "" {
		mounts = append(mounts, sandboxruntime.BindMount{
			Source:   s.SofaRWRootDir,
			Target:   sandboxruntime.ContainerNibRWRoot,
			ReadOnly: false,
		})
	}
	return mounts
}

func dualRootHarnessMounts(s SofaNodeContainerSpec) []sandboxruntime.BindMount {
	mounts, _, err := sandboxruntime.DeduplicateHarnessMounts([]sandboxruntime.RoleHarnessInput{
		{Role: NodeWorkRole, HostDir: s.WorkHarnessDir},
		{Role: NodeQCRole, HostDir: s.QCHarnessDir},
		{Role: NodeExpert1Role, HostDir: s.Expert1HarnessDir},
		{Role: NodeExpert2Role, HostDir: s.Expert2HarnessDir},
	})
	if err != nil {
		return nil
	}
	return mounts
}
