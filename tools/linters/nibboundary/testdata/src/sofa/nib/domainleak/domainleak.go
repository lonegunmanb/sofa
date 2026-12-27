package domainleak

const EnvPrefix = "SOFA_API_TOKEN" // want `\[NIB004\].*SOFA_API_TOKEN`

const TopicPrefix = "sofa.worker.events" // want `\[NIB004\].*sofa\.worker\.events`

const BaseRef = "sofa/base" // want `\[NIB004\].*sofa/base`

const RemoteRef = "refs/heads/sofa/feature-x" // want `\[NIB004\].*sofa/feature-x`

const MixedModuleAndRef = "github.com/lonegunmanb/sofa/nib/blob sofa/mixed-ref" // want `\[NIB004\].*sofa/mixed-ref`

const MountPath = "/.sofa/artifacts" // want `\[NIB004\].*/.sofa/artifacts`

const MountRaw = `/.sofa/rw` // want `\[NIB004\].*/.sofa/rw`

const EscapedEnv = "\x53OFA_ESCAPED_TOKEN" // want `\[NIB004\].*SOFA_ESCAPED_TOKEN`

const MultiLeak = "SOFA_A sofa.b /.sofa/c" // want `SOFA_A` `sofa\.b` `/.sofa/c`

type SofaConfig struct { // want `\[NIB004\].*exported type "SofaConfig"`
	SofaField string // want `\[NIB004\].*exported field "SofaField"`
	FooSofa   int    // want `\[NIB004\].*exported field "FooSofa"`
}

const SOFAEnv = "x" // want `\[NIB004\].*exported const "SOFAEnv"`

var DefaultSofaDir = "/tmp" // want `\[NIB004\].*exported var "DefaultSofaDir"`

func SofaHelper() {} // want `\[NIB004\].*exported func "SofaHelper"`

func (SofaConfig) FooSofaMethod() {} // want `\[NIB004\].*exported method "FooSofaMethod"`

type SofaService interface { // want `\[NIB004\].*exported type "SofaService"`
	SofaCall() // want `\[NIB004\].*exported method "SofaCall"`
	NibCall()
}

type Sofas struct{}
