package neutral

const ModulePath = "github.com/lonegunmanb/sofa/nib/blob"

const ModuleURL = "https://github.com/lonegunmanb/sofa/nib/blob"

const OuterModulePath = "github.com/lonegunmanb/sofa/pkg/foo"

const NestedModulePath = "github.com/example/org/sofa/base"

const ExampleModulePath = "example.com/org/sofa/base"

const ProtoImportFragment = "unmanb/sofa/nib/pkg/nibexecutor/"

const NibTopic = "nib.worker.events"

const NibRef = "nib/base"

const NibMount = "/.nib/artifacts"

const LowercaseEnv = "sofa_api_token"

const BoundaryRef = "my_sofa/base"

const DomainLike = "foo.sofa.bar"

const BareValue = "sofa"

type NibConfig struct {
	WorkerDir string
	Sofas     []string
}

const NibEnv = "NIB_API_TOKEN"

var DefaultNibDir = "nib"

func NibHelper() {}

type NibService interface {
	WorkerCall()
}
