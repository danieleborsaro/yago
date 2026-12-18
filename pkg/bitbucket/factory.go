package bitbucket

import (
	"github.com/danieleborsaro/yago/pkg/wrapper"
	"github.com/spf13/cobra"
)

type BitbucketFactory struct{}

func (f *BitbucketFactory) Name() string {
	return "bitbucket"
}

func (f *BitbucketFactory) CreateParser(env string, envVars map[string]string) wrapper.Parser {
	return wrapper.NewBaseParser(env, envVars)
}

func (f *BitbucketFactory) CreateService(baseDir string, enableInterpolation bool) wrapper.Service {
	return wrapper.NewBaseService(baseDir, enableInterpolation)
}

func (f *BitbucketFactory) CreateCLICommand() *cobra.Command {
	return NewBitbucketCommand()
}

func init() {
	wrapper.Register(&BitbucketFactory{})
}
