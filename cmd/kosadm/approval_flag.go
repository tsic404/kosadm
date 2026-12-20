package main

import (
	"flag"

	"github.com/tsic404/kosd/pkg/approval"
)

// approvalFileFlag keeps the parameter's presence distinct from an empty path.
// Shape errors (missing, repeated or empty) are reported by
// validateApprovalFlagShape so the command controls when its ADM-C-71 check
// runs relative to earlier input checks (ADM-C-72).
type approvalFileFlag struct {
	set  bool
	path string
}

func (f *approvalFileFlag) String() string { return f.path }

func (f *approvalFileFlag) Set(value string) error {
	f.set = true
	f.path = value
	return nil
}

type booleanFlag interface {
	IsBoolFlag() bool
}

// validateApprovalFlagShape walks the arguments with the same rules as
// flag.FlagSet.Parse so a missing or repeated option reports the ADM-C-71
// SharedDeleteApprovalInvalid code instead of the parser's generic usage
// error. The walk stops wherever the standard parser stops, so values consumed
// by other options and arguments after "--" or a positional are not misread.
func validateApprovalFlagShape(set *flag.FlagSet, args []string) error {
	count := 0
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if len(argument) < 2 || argument[0] != '-' {
			break
		}
		numMinuses := 1
		if argument[1] == '-' {
			numMinuses = 2
			if len(argument) == 2 {
				break
			}
		}
		name := argument[numMinuses:]
		if name == "" || name[0] == '-' || name[0] == '=' {
			break
		}
		hasValue := false
		value := ""
		for position := 1; position < len(name); position++ {
			if name[position] == '=' {
				value = name[position+1:]
				hasValue = true
				name = name[:position]
				break
			}
		}
		if name == "shared-class-delete-approvals" {
			if !hasValue {
				if index+1 >= len(args) {
					return approval.CodeError(approval.CodeInvalid, "--shared-class-delete-approvals needs a FILE")
				}
				index++
				value = args[index]
			}
			if value == "" {
				return approval.CodeError(approval.CodeInvalid, "--shared-class-delete-approvals needs a FILE")
			}
			if count > 0 {
				return approval.CodeError(approval.CodeInvalid, "--shared-class-delete-approvals may be given only once")
			}
			count++
			continue
		}
		defined := set.Lookup(name)
		if defined == nil {
			break
		}
		if boolean, ok := defined.Value.(booleanFlag); ok && boolean.IsBoolFlag() {
			continue
		}
		if !hasValue {
			if index+1 >= len(args) {
				break
			}
			index++
		}
	}
	return nil
}

// completeMissingFlagValue appends an empty value only for the options whose
// command-level checks own a missing value: --image (ADM-C-72) and
// --shared-class-delete-approvals (ADM-C-71). Every other option keeps
// flag.FlagSet's missing-argument error, so a bare --kubeconfig cannot become
// an empty value that falls back to the default cluster. The walk follows the
// parser's consumption rules, including boolean options and values that start
// with '-'.
func completeMissingFlagValue(set *flag.FlagSet, args []string) []string {
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if len(argument) < 2 || argument[0] != '-' {
			return args
		}
		numMinuses := 1
		if argument[1] == '-' {
			numMinuses = 2
			if len(argument) == 2 {
				return args
			}
		}
		name := argument[numMinuses:]
		if name == "" || name[0] == '-' || name[0] == '=' {
			return args
		}
		hasValue := false
		for position := 1; position < len(name); position++ {
			if name[position] == '=' {
				hasValue = true
				name = name[:position]
				break
			}
		}
		defined := set.Lookup(name)
		if defined == nil {
			return args
		}
		if boolean, ok := defined.Value.(booleanFlag); ok && boolean.IsBoolFlag() {
			continue
		}
		if hasValue {
			continue
		}
		if index+1 >= len(args) {
			switch name {
			case "image", "shared-class-delete-approvals":
			default:
				return args
			}
			completed := make([]string, 0, len(args)+1)
			completed = append(completed, args...)
			return append(completed, "")
		}
		index++
	}
	return args
}
