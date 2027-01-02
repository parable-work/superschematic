package generator

import (
	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
)

// A service has one run per stack build, even when the same API is
// served by multiple deployables or embedded into several environments.
// Prepare each language's output once, including all changes to its
// dependencies, derivers and modules. Entrypoint planning only reads it.
// Any error or missing output stops planning immediately.
type servedService struct {
	run
	goAPI      *apigen.APIOutput
	tsAPI      *tsrestgen.APIOutput
	tsConfig   *envgen.ConfigOutput
	rust       *rustrestgen.APIOutput
	rustConfig *envgen.ConfigOutput
}

func (s *servedService) goServerOutput() (*apigen.APIOutput, error) {
	if s.goAPI == nil {
		output, err := s.run.goServerOutput()
		if err != nil {
			return nil, err
		}
		s.goAPI = output
	}
	return s.goAPI, nil
}

func (s *servedService) typeScriptAPI() (*tsrestgen.APIOutput, *envgen.ConfigOutput, error) {
	if s.tsAPI == nil {
		output, cfg, err := s.run.typeScriptAPI()
		if err != nil {
			return nil, nil, err
		}
		s.tsAPI, s.tsConfig = output, cfg
	}
	return s.tsAPI, s.tsConfig, nil
}

func (s *servedService) rustAPI() (*rustrestgen.APIOutput, *envgen.ConfigOutput, error) {
	if s.rust == nil {
		output, cfg, err := s.run.rustAPI()
		if err != nil {
			return nil, nil, err
		}
		s.rust, s.rustConfig = output, cfg
	}
	return s.rust, s.rustConfig, nil
}
