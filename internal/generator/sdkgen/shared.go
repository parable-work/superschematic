package sdkgen

import (
	"sync"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
)

type sharedTools struct {
	api  *apigen.APIOutput
	load func() (*toolModel, error)
}

func (s *sharedTools) SourceAPI() *apigen.APIOutput { return s.api }

func sharedModel(api *apigen.APIOutput) (*toolModel, error) {
	if api != nil && api.SDKModel != nil && api.SDKModel.SourceAPI() == api {
		if source, ok := api.SDKModel.(*sharedTools); ok {
			return source.load()
		}
	}
	return nil, nil
}

// ShareTools gives one API generation run a single lazy TypeScript SDK
// and tool catalog. Tools are read-only. A language adapting the method
// bindings must copy the affected slices before writing them.
func ShareTools(api *apigen.APIOutput, build func() (*SDKOutput, error), clock codegen.Clock) {
	load := sync.OnceValues(func() (*toolModel, error) {
		sdk, err := build()
		if err != nil {
			return nil, err
		}
		tools, err := GenerateTools(sdk, api, clock)
		if err != nil {
			return nil, err
		}
		return &toolModel{sdk: sdk, tools: tools}, nil
	})
	api.SDKModel = &sharedTools{api: api, load: load}
}

type toolModel struct {
	sdk   *SDKOutput
	tools *ToolsOutput
}

// SharedSDK returns the client that accompanies the shared tool catalog.
func SharedSDK(api *apigen.APIOutput, clock codegen.Clock) (*SDKOutput, error) {
	model, err := sharedModel(api)
	if err != nil {
		return nil, err
	}
	if model != nil {
		return model.sdk, nil
	}
	return Generate(api, nil, clock)
}

// ToolsFor reads the shared tool catalog, or derives it for a standalone
// writer. A standalone TypeScript writer already has a client to use.
func ToolsFor(api *apigen.APIOutput, sdk *SDKOutput, clock codegen.Clock) (*ToolsOutput, error) {
	model, err := sharedModel(api)
	if err != nil {
		return nil, err
	}
	if model != nil {
		return model.tools, nil
	}
	if sdk == nil {
		sdk, err = Generate(api, nil, clock)
		if err != nil {
			return nil, err
		}
	}
	return GenerateTools(sdk, api, clock)
}
