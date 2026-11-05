package cel

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"
)

type openFoundryLib struct{}

func (l *openFoundryLib) CompileOptions() []cel.EnvOption {
	return []cel.EnvOption{
		cel.Function("has_link",
			cel.Overload("has_link_dyn_string",
				[]*cel.Type{cel.DynType, cel.StringType},
				cel.BoolType,
				cel.BinaryBinding(hasLinkImpl),
			),
		),
		cel.Function("count_links",
			cel.Overload("count_links_dyn_string",
				[]*cel.Type{cel.DynType, cel.StringType},
				cel.IntType,
				cel.BinaryBinding(countLinksImpl),
			),
		),
		cel.Function("hasRole",
			cel.MemberOverload("dyn_hasRole_string",
				[]*cel.Type{cel.DynType, cel.StringType},
				cel.BoolType,
				cel.BinaryBinding(hasRoleImpl),
			),
		),
		cel.Function("hasPermission",
			cel.MemberOverload("dyn_hasPermission_string_string",
				[]*cel.Type{cel.DynType, cel.StringType, cel.StringType},
				cel.BoolType,
				cel.FunctionBinding(hasPermissionImpl),
			),
		),
		cel.Function("duration",
			cel.Overload("string_to_duration",
				[]*cel.Type{cel.StringType},
				cel.DurationType,
				cel.UnaryBinding(durationISO8601Impl),
			),
		),
		cel.Function("validateJsonSchema",
			cel.Overload("validateJsonSchema_dyn_string",
				[]*cel.Type{cel.DynType, cel.StringType},
				cel.BoolType,
				cel.BinaryBinding(validateJsonSchemaImpl),
			),
		),
	}
}

func (l *openFoundryLib) ProgramOptions() []cel.ProgramOption {
	return nil
}

func hasLinkImpl(lhs, rhs ref.Val) ref.Val {
	linkType, ok := rhs.(types.String)
	if !ok {
		return types.NewErr("has_link: linkType must be a string")
	}
	linksVal := extractField(lhs, "_links")
	if linksVal == nil {
		return types.Bool(false)
	}
	return types.Bool(extractField(linksVal, string(linkType)) != nil)
}

func countLinksImpl(lhs, rhs ref.Val) ref.Val {
	linkType, ok := rhs.(types.String)
	if !ok {
		return types.NewErr("count_links: linkType must be a string")
	}
	linksVal := extractField(lhs, "_links")
	if linksVal == nil {
		return types.Int(0)
	}
	linkList := extractField(linksVal, string(linkType))
	if linkList == nil {
		return types.Int(0)
	}
	if lister, ok := linkList.(traits.Lister); ok {
		return lister.Size()
	}
	return types.Int(1)
}

func hasRoleImpl(lhs, rhs ref.Val) ref.Val {
	role, ok := rhs.(types.String)
	if !ok {
		return types.NewErr("hasRole: role must be a string")
	}
	rolesVal := extractField(lhs, "roles")
	if rolesVal == nil {
		return types.Bool(false)
	}
	if lister, ok := rolesVal.(traits.Lister); ok {
		it := lister.Iterator()
		for it.HasNext() == types.True {
			if it.Next().Equal(role) == types.True {
				return types.Bool(true)
			}
		}
	}
	return types.Bool(false)
}

func hasPermissionImpl(args ...ref.Val) ref.Val {
	if len(args) != 3 {
		return types.NewErr("hasPermission: expected 3 arguments (actor, permission, resource)")
	}
	permission, ok := args[1].(types.String)
	if !ok {
		return types.NewErr("hasPermission: permission must be a string")
	}
	resource, ok := args[2].(types.String)
	if !ok {
		return types.NewErr("hasPermission: resource must be a string")
	}
	permsVal := extractField(args[0], "permissions")
	if permsVal == nil {
		return types.Bool(false)
	}
	if lister, ok := permsVal.(traits.Lister); ok {
		it := lister.Iterator()
		for it.HasNext() == types.True {
			entry := it.Next()
			pVal := extractField(entry, "permission")
			rVal := extractField(entry, "resource")
			if pVal != nil && rVal != nil &&
				pVal.Equal(permission) == types.True &&
				rVal.Equal(resource) == types.True {
				return types.Bool(true)
			}
		}
	}
	return types.Bool(false)
}

func durationISO8601Impl(arg ref.Val) ref.Val {
	s, ok := arg.(types.String)
	if !ok {
		return types.NewErr("duration: argument must be a string")
	}
	str := string(s)
	d, err := parseISO8601Duration(str)
	if err != nil {
		goDur, goErr := time.ParseDuration(str)
		if goErr != nil {
			return types.NewErr("duration: invalid duration %q: %v", str, err)
		}
		return types.Duration{Duration: goDur}
	}
	return types.Duration{Duration: d}
}

func validateJsonSchemaImpl(data, schemaURI ref.Val) ref.Val {
	uriStr, ok := schemaURI.(types.String)
	if !ok {
		return types.NewErr("validateJsonSchema: schemaUri must be a string")
	}
	schema := strings.TrimSpace(string(uriStr))
	if !strings.HasPrefix(schema, "{") {
		return types.Bool(true)
	}
	native := data.Value()
	jsonBytes, err := json.Marshal(native)
	if err != nil {
		return types.NewErr("validateJsonSchema: failed to marshal data to JSON: %v", err)
	}
	var dataVal any
	if err := json.Unmarshal(jsonBytes, &dataVal); err != nil {
		return types.NewErr("validateJsonSchema: failed to unmarshal data JSON: %v", err)
	}
	var schemaVal any
	if err := json.Unmarshal([]byte(schema), &schemaVal); err != nil {
		return types.NewErr("validateJsonSchema: invalid JSON Schema: %v", err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("inline.json", schemaVal); err != nil {
		return types.NewErr("validateJsonSchema: invalid JSON Schema: %v", err)
	}
	sch, err := compiler.Compile("inline.json")
	if err != nil {
		return types.NewErr("validateJsonSchema: failed to compile JSON Schema: %v", err)
	}
	if err := sch.Validate(dataVal); err != nil {
		return types.Bool(false)
	}
	return types.Bool(true)
}

// parseISO8601Duration parses P[nD]T[nH][nM][nS].
func parseISO8601Duration(s string) (time.Duration, error) {
	if len(s) == 0 || s[0] != 'P' {
		return 0, fmt.Errorf("ISO 8601 duration must start with 'P': %q", s)
	}
	s = s[1:]
	var d time.Duration
	var inTime bool
	for len(s) > 0 {
		if s[0] == 'T' {
			inTime = true
			s = s[1:]
			continue
		}
		numEnd := 0
		for numEnd < len(s) && s[numEnd] >= '0' && s[numEnd] <= '9' {
			numEnd++
		}
		if numEnd == 0 || numEnd >= len(s) {
			return 0, fmt.Errorf("invalid ISO 8601 duration component in %q", s)
		}
		var n int
		for _, c := range s[:numEnd] {
			n = n*10 + int(c-'0')
		}
		unit := s[numEnd]
		s = s[numEnd+1:]
		switch {
		case !inTime && unit == 'D':
			d += time.Duration(n) * 24 * time.Hour
		case inTime && unit == 'H':
			d += time.Duration(n) * time.Hour
		case inTime && unit == 'M':
			d += time.Duration(n) * time.Minute
		case inTime && unit == 'S':
			d += time.Duration(n) * time.Second
		default:
			return 0, fmt.Errorf("unexpected unit %c (inTime=%v) in ISO 8601 duration", unit, inTime)
		}
	}
	return d, nil
}

func extractField(v ref.Val, field string) ref.Val {
	if v == nil {
		return nil
	}
	if mapper, ok := v.(traits.Mapper); ok {
		found, ok := mapper.Find(types.String(field))
		if !ok || found == nil {
			return nil
		}
		return found
	}
	if indexer, ok := v.(traits.Indexer); ok {
		result := indexer.Get(types.String(field))
		if types.IsError(result) {
			return nil
		}
		return result
	}
	return nil
}
