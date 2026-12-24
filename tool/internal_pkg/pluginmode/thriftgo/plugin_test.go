// Copyright 2026 CloudWeGo Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//   http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package thriftgo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cloudwego/thriftgo/parser"
	"github.com/cloudwego/thriftgo/plugin"

	"github.com/cloudwego/kitex/internal/test"
	"github.com/cloudwego/kitex/tool/internal_pkg/generator"
)

func TestCustomTemplateNamespace(t *testing.T) {
	const (
		module = "example.com/demo"
		idl    = `
namespace go api.hello

service First { void ping() }
service Second { void ping() }
`
	)
	tplDir := t.TempDir()
	err := os.WriteFile(filepath.Join(tplDir, "info.yaml"),
		[]byte("path: info.txt\nbody: '{{.Namespace}} {{.ServiceName}}'\n"), 0o644)
	test.Assert(t, err == nil, err)

	for _, use := range []string{"", module + "/kitex_gen"} {
		t.Run("use="+use, func(t *testing.T) {
			ast, err := parser.ParseString("hello.thrift", idl)
			test.Assert(t, err == nil, err)

			outputPath := t.TempDir()
			cfg := &generator.Config{
				IDLType:       "thrift",
				IDL:           "hello.thrift",
				ModuleName:    module,
				PackagePrefix: module + "/kitex_gen",
				OutputPath:    outputPath,
				GenPath:       "kitex_gen",
				TemplateDir:   tplDir,
				Use:           use,
			}
			resp := HandleRequest(&plugin.Request{
				Language:            "go",
				GeneratorParameters: []string{"package_prefix=" + cfg.PackagePrefix},
				PluginParameters:    cfg.Pack(),
				OutputPath:          "kitex_gen",
				Recursive:           use == "",
				AST:                 ast,
			})

			var got string
			if use == "" {
				test.Assert(t, resp.Error == nil, resp.GetError())
				for _, f := range resp.Contents {
					if filepath.Base(f.GetName()) == "info.txt" {
						got = f.Content
					}
				}
			} else {
				// with -use, the files are written directly instead of being returned to thriftgo
				test.Assert(t, resp.GetError() == TheUseOptionMessage, resp.GetError())
				content, err := os.ReadFile(filepath.Join(outputPath, "info.txt"))
				test.Assert(t, err == nil, err)
				got = string(content)
			}
			test.Assert(t, got == "api.hello Second", got)
		})
	}
}
