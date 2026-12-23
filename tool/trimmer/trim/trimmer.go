// Copyright 2023 CloudWeGo Authors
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

package trim

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/cloudwego/thriftgo/utils/dir_utils"

	"github.com/dlclark/regexp2"

	"github.com/cloudwego/thriftgo/parser"
	"github.com/cloudwego/thriftgo/semantic"
)

type Trimmer struct {
	files []string
	// ast of the file
	asts map[string]*parser.Thrift
	// mark the parts of the file's ast that is used
	marks  map[string]map[interface{}]struct{}
	outDir string
	// use -m
	trimMethods            []*regexp2.Regexp
	matchGoName            bool
	trimMethodValid        []bool
	preserveRegex          *regexp.Regexp
	forceTrimming          bool
	preservedStructsMap    map[string]struct{}
	disablePreserveComment bool
	extServices            []*parser.Service
	PreservedFiles         []string
	preserveFileStructs    map[*parser.StructLike]struct{}
	preserveCache          map[*parser.StructLike]bool
	keptPartCache          map[*parser.Thrift]bool
}

type TrimASTArg struct {
	Ast                    *parser.Thrift
	TrimMethods            []string
	Preserve               *bool
	MatchGoName            *bool
	DisablePreserveComment *bool
	PreserveStructs        []string
	PreservedFiles         []string
	IncludeDirs            []string
}

type TrimResultInfo struct {
	StructsTrimmed int
	FieldsTrimmed  int
	StructsTotal   int
	FieldsTotal    int
}

func (t *TrimResultInfo) StructsLeft() int {
	return t.StructsTotal - t.StructsTrimmed
}

func (t *TrimResultInfo) FieldsLeft() int {
	return t.FieldsTotal - t.FieldsTrimmed
}

func (t *TrimResultInfo) StructTrimmedPercentage() float64 {
	return float64(t.StructsTrimmed) / float64(t.StructsTotal) * 100
}

func (t *TrimResultInfo) FieldTrimmedPercentage() float64 {
	return float64(t.FieldsTrimmed) / float64(t.FieldsTotal) * 100
}

// TrimAST parse the cfg and trim the single AST
func TrimAST(arg *TrimASTArg) (trimResultInfo *TrimResultInfo, err error) {
	var preservedStructs, preservedFiles []string
	preservedStructs = arg.PreserveStructs
	preservedFiles = arg.PreservedFiles
	if wd, err := dir_utils.Getwd(); err == nil {
		cfg := ParseYamlConfig(wd)
		if cfg != nil {
			if len(arg.TrimMethods) == 0 && len(cfg.Methods) > 0 {
				arg.TrimMethods = cfg.Methods
			}
			if arg.Preserve == nil && !(*cfg.Preserve) {
				preserve := false
				arg.Preserve = &preserve
			}
			if arg.MatchGoName == nil && cfg.MatchGoName != nil {
				arg.MatchGoName = cfg.MatchGoName
			}
			if arg.DisablePreserveComment == nil && cfg.DisablePreserveComment != nil {
				arg.DisablePreserveComment = cfg.DisablePreserveComment
			}
			if len(preservedStructs) == 0 {
				preservedStructs = cfg.PreservedStructs
			}
			if len(preservedFiles) == 0 {
				preservedFiles = cfg.PreservedFiles
			}
		}
	}
	forceTrim := false
	if arg.Preserve != nil {
		forceTrim = !*arg.Preserve
	}
	matchGoName := false
	if arg.MatchGoName != nil {
		matchGoName = *arg.MatchGoName
	}
	// optimize 整理配置文件的写法
	disablePreserveComment := false
	if arg.DisablePreserveComment != nil {
		disablePreserveComment = *arg.DisablePreserveComment
	}
	return doTrimAST(arg.Ast, arg.TrimMethods, forceTrim, matchGoName, disablePreserveComment, preservedStructs, preservedFiles)
}

// doTrimAST trim the single AST, pass method names if -m specified
func doTrimAST(ast *parser.Thrift, trimMethods []string, forceTrimming, matchGoName, disablePreserveComment bool, preservedStructs, preserveFiles []string) (
	trimResultInfo *TrimResultInfo, err error) {
	trimmer, err := newTrimmer(nil, "")
	if err != nil {
		return nil, err
	}
	trimmer.asts[ast.Filename] = ast
	trimmer.trimMethods = make([]*regexp2.Regexp, len(trimMethods))
	trimmer.trimMethodValid = make([]bool, len(trimMethods))
	trimmer.forceTrimming = forceTrimming
	trimmer.matchGoName = matchGoName
	if len(ast.Services) > 0 {
		for i, method := range trimMethods {
			parts := strings.Split(method, ".")
			if len(parts) < 2 {
				if len(ast.Services) == 1 {
					trimMethods[i] = ast.Services[0].Name + "." + method
				} else {
					trimMethods[i] = ast.Services[len(ast.Services)-1].Name + "." + method
					// println("please specify service name!\n  -m usage: -m [service_name.method_name]")
					// os.Exit(2)
				}
			}
			trimmer.trimMethods[i], err = regexp2.Compile(trimMethods[i], 0)
			if err != nil {
				return nil, err
			}
		}
	}
	// 预处理：将 preservedStructs 数组转换为 map
	trimmer.preservedStructsMap = make(map[string]struct{}, len(preservedStructs))
	for _, name := range preservedStructs {
		trimmer.preservedStructsMap[name] = struct{}{}
	}

	trimmer.disablePreserveComment = disablePreserveComment

	before := countStructs(ast, make(map[*parser.Thrift]trimCounts))
	trimmer.loadPreserveFiles(ast, preserveFiles)
	trimmer.markAST(ast)
	trimmer.traversal(ast, ast.Filename)
	after := countStructs(ast, make(map[*parser.Thrift]trimCounts))
	if path := parser.CircleDetect(ast); len(path) > 0 {
		return nil, fmt.Errorf("found include circle:\n\t%s", path)
	}
	checker := semantic.NewChecker(semantic.Options{FixWarnings: true})
	_, err = checker.CheckAll(ast)
	if err != nil {
		return nil, err
	}
	err = semantic.ResolveSymbols(ast)
	if err != nil {
		return nil, err
	}

	for i, method := range trimMethods {
		if !trimmer.trimMethodValid[i] {
			fmt.Printf("warning: method %s not found in %s!\n", method, ast.Filename)
		}
	}

	return &TrimResultInfo{
		StructsTrimmed: before.structs - after.structs,
		FieldsTrimmed:  before.fields - after.fields,
		StructsTotal:   before.structs,
		FieldsTotal:    before.fields,
	}, nil
}

// Trim to trim thrift files to remove unused fields
func Trim(files, includeDir []string, outDir string) error {
	trimmer, err := newTrimmer(files, outDir)
	if err != nil {
		return err
	}

	for _, filename := range files {
		// go through parse process
		ast, err := parser.ParseFile(filename, includeDir, true)
		check(err)
		if path := parser.CircleDetect(ast); len(path) > 0 {
			check(fmt.Errorf("found include circle:\n\t%s", path))
		}
		checker := semantic.NewChecker(semantic.Options{FixWarnings: true})
		_, err = checker.CheckAll(ast)
		check(err)
		check(semantic.ResolveSymbols(ast))
		trimmer.asts[filename] = ast
		trimmer.markAST(ast)
		// TODO: handle multi files and dump to 'xxx.thrift'
	}

	return nil
}

type trimCounts struct {
	structs, fields int
}

// TrimResultInfo counts shared definitions once per include path. Reuse the
// subtree totals for each incoming edge without walking its descendants again.
func countStructs(ast *parser.Thrift, memo map[*parser.Thrift]trimCounts) trimCounts {
	if counts, ok := memo[ast]; ok {
		return counts
	}
	var counts trimCounts
	counts.structs = len(ast.Structs) + len(ast.Includes) + len(ast.Services) + len(ast.Unions) + len(ast.Exceptions)
	for _, v := range ast.Structs {
		counts.fields += len(v.Fields)
	}
	for _, v := range ast.Services {
		counts.fields += len(v.Functions)
	}
	for _, v := range ast.Unions {
		counts.fields += len(v.Fields)
	}
	for _, v := range ast.Exceptions {
		counts.fields += len(v.Fields)
	}
	for _, v := range ast.Includes {
		child := countStructs(v.Reference, memo)
		counts.structs += child.structs
		counts.fields += child.fields
	}
	memo[ast] = counts
	return counts
}

// make and init a trimmer with related parameters
func newTrimmer(files []string, outDir string) (*Trimmer, error) {
	trimmer := &Trimmer{
		files:  files,
		outDir: outDir,
	}
	trimmer.asts = make(map[string]*parser.Thrift)
	trimmer.marks = make(map[string]map[interface{}]struct{})
	pattern := `(?m)^[\s]*(\/\/|#)[\s]*@preserve[\s]*$`
	trimmer.preserveRegex = regexp.MustCompile(pattern)
	trimmer.preserveCache = make(map[*parser.StructLike]bool, 200)
	trimmer.keptPartCache = make(map[*parser.Thrift]bool, 200)
	return trimmer, nil
}

func check(err error) {
	if err != nil {
		println(err.Error())
		os.Exit(2)
	}
}
