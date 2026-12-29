// Copyright 2024 Posit Software, PBC
// SPDX-License-Identifier: Apache-2.0

// Package gcfgenv allows reading gcfg configurations (see
// https://gopkg.in/gcfg.v1) that respect overrides specified in environment
// variables.
package gcfgenv

import (
	"bytes"
	"encoding"
	"fmt"
	"io"
	"math/big"
	"os"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/gcfg.v1"
	"gopkg.in/gcfg.v1/types"
)

// Report names the environment variables a read looked at, by what happened to
// them. It never holds values, which may be secrets.
type Report struct {
	// Applied lists the variables that set a field, sorted.
	Applied []string
	// Unused lists the variables that carry the prefix followed by a
	// section's name and an underscore, but set nothing, sorted. A
	// variable that carries the prefix but names no section is left out,
	// since it may belong to something else. Unused is nil when the
	// prefix is empty, because then every variable would qualify.
	Unused []string
}

// ReadFileWithEnvInto reads the gcfg-formatted file at filename, injects any
// overrides from the process's environment variables (prefixed with envPrefix),
// and sets these values in the corresponding fields of config.
func ReadFileWithEnvInto(filename string, envPrefix string, config interface{}) error {
	_, err := ReadFileWithEnvIntoReport(filename, envPrefix, config)
	return err
}

// ReadWithEnvInto reads gcfg-formatted data from r, injects any overrides from
// the process's environment variables (prefixed with envPrefix), and sets these
// values in the corresponding fields of config.
func ReadWithEnvInto(r io.Reader, envPrefix string, config interface{}) error {
	_, err := ReadWithEnvIntoReport(r, envPrefix, config)
	return err
}

// ReadFileWithEnvIntoReport is ReadFileWithEnvInto, and also reports which
// environment variables were applied and which were not. See
// ReadWithEnvIntoReport.
func ReadFileWithEnvIntoReport(filename string, envPrefix string, config interface{}) (Report, error) {
	f, err := os.Open(filename)
	if err != nil {
		return Report{}, err
	}
	defer f.Close()
	maybeSkipBOM(f)
	return ReadWithEnvIntoReport(f, envPrefix, config)
}

// ReadWithEnvIntoReport is ReadWithEnvInto, and also reports which environment
// variables were applied and which were not. The report is complete when the
// error is nil or only carries gcfg's non-fatal warnings (see gcfg.FatalOnly),
// and is empty otherwise.
func ReadWithEnvIntoReport(r io.Reader, envPrefix string, config interface{}) (Report, error) {
	env := mapFromEnviron(os.Environ())
	return readWithMapIntoReport(r, env, envPrefix, config)
}

var utf8BOM = []byte("\ufeff")

func maybeSkipBOM(r io.ReadSeeker) {
	b := make([]byte, len(utf8BOM))
	read, err := r.Read(b)
	if err == nil && read == len(utf8BOM) {
		// If we don't find a BOM, we need to seek back over the bytes
		// we've read.
		if !bytes.Equal(b, utf8BOM) {
			// We can ignore errors here, they will resurface later
			// when reading.
			r.Seek(int64(-read), 1)
		}
		return
	}
	// We can ignore errors here, they will resurface later while reading.
	return
}

func mapFromEnviron(environ []string) map[string]string {
	out := make(map[string]string, len(environ))
	for _, entry := range environ {
		parts := strings.SplitN(entry, "=", 2)
		out[parts[0]] = parts[1]
	}
	return out
}

func readWithMapInto(r io.Reader, env map[string]string, prefix string, config interface{}) error {
	_, err := readWithMapIntoReport(r, env, prefix, config)
	return err
}

func readWithMapIntoReport(r io.Reader, env map[string]string, prefix string, config interface{}) (Report, error) {
	var upstreamErr error
	upstreamErr = gcfg.ReadInto(config, r)
	if gcfg.FatalOnly(upstreamErr) != nil {
		return Report{}, upstreamErr
	}
	if prefix != "" && !strings.HasSuffix(prefix, "_") {
		prefix = prefix + "_"
	}
	// We can assert that config is a pointer to a struct at this point.
	ref := reflect.ValueOf(config).Elem()
	report, err := setGcfgWithEnvMap(ref, prefix, env)
	if err != nil {
		return Report{}, err
	}
	return report, upstreamErr
}

func fieldToEnvVar(field reflect.StructField) string {
	// Everything after the first comma is an option such as `int=dho`, not
	// part of the name.
	name, _, _ := strings.Cut(field.Tag.Get("gcfg"), ",")
	if name != "" {
		// we need to replace dashes with underscores for consistency
		// with field.Name, which uses this convention automatically
		return strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
	}
	// A tag that carries only options, such as `gcfg:",int=dho"`, leaves the
	// field named after itself.
	return strings.ToUpper(field.Name)
}

// flatField describes one field addressable by environment variable, after
// flattening anonymous embedded structs.
type flatField struct {
	// name is the environment variable component for this field.
	name string
	// index is the field index path, for reflect.Value.FieldByIndex.
	index []int
	// intMode is the field's own `int=` override, or zero for none.
	intMode types.IntMode
	// settable is false for an exported embedded struct, or pointer to
	// one, whose type cannot be parsed from text. Such a field still takes
	// part in name resolution, and can still be a section, but a property
	// of that name is never set.
	settable bool
}

var textUnmarshalerType = reflect.TypeOf((*encoding.TextUnmarshaler)(nil)).Elem()

// flatFields returns the fields of a struct that an environment variable can
// name, flattening anonymous embedded structs.
//
// gcfg reaches an embedded struct two ways, and so do we:
//
//   - Its fields are addressable as though they had been declared on the outer
//     struct. Without this, a property the configuration file exposes normally
//     is silently unreachable.
//   - The embedded struct itself is addressable by its type name. As a
//     property, that is only useful when its type can be parsed from text, as
//     with an embedded time.Time, so any other type is marked as not settable.
//     gcfg accepts such a name and then fails to parse it; we leave the
//     variable unused instead. Embedding an unexported type is the exception:
//     gcfg requires the field to be settable, and reflect refuses for an
//     unexported embedded field, so only its promoted fields can be reached.
//
// An embedded pointer to a struct is addressable by its type name on the same
// terms, but its own fields are not reached.
//
// Shadowing follows Go's promotion rules: a field at a shallower depth hides a
// same-named field at a deeper one, and two same-named fields at the same depth
// are both unreachable. That applies to a name collision within a single struct
// too, matching gcfg, which reports such a name as unstorable rather than
// picking one of them.
func flatFields(t reflect.Type) []flatField {
	type candidate struct {
		field flatField
		depth int
		// count is the number of fields seen at depth, so that we can
		// drop ambiguous names.
		count int
	}
	byName := make(map[string]*candidate)
	var order []string

	add := func(sf reflect.StructField, index []int, depth int, settable bool) {
		name := fieldToEnvVar(sf)
		field := flatField{name: name, index: index, intMode: intModeFromTag(sf), settable: settable}
		found, ok := byName[name]
		if !ok {
			byName[name] = &candidate{
				field: field,
				depth: depth,
				count: 1,
			}
			order = append(order, name)
			return
		}
		switch {
		case depth < found.depth:
			found.field = field
			found.depth = depth
			found.count = 1
		case depth == found.depth:
			found.count++
		}
	}

	var walk func(reflect.Type, []int, int)
	walk = func(st reflect.Type, prefix []int, depth int) {
		for i := 0; i < st.NumField(); i++ {
			sf := st.Field(i)
			index := append(append(make([]int, 0, len(prefix)+1), prefix...), i)
			if sf.Anonymous && sf.Type.Kind() == reflect.Struct {
				// The embedded struct itself, but only when it is
				// exported: reflect will not set an unexported
				// embedded field, and gcfg drops candidates it
				// cannot set before it resolves a name, so
				// registering one here would let it cancel a real
				// field that shares its name.
				if sf.IsExported() {
					add(sf, index, depth, reflect.PointerTo(sf.Type).Implements(textUnmarshalerType))
				}
				// Then its own fields, one level deeper, so that
				// the outer struct's fields shadow them.
				walk(sf.Type, index, depth+1)
				continue
			}
			if !sf.IsExported() {
				continue
			}
			settable := true
			if sf.Anonymous && sf.Type.Kind() == reflect.Ptr && sf.Type.Elem().Kind() == reflect.Struct {
				// An embedded pointer to a struct is addressable by
				// its type name on the same terms. Its own fields
				// are not walked.
				settable = sf.Type.Implements(textUnmarshalerType)
			}
			add(sf, index, depth, settable)
		}
	}
	walk(t, nil, 0)

	out := make([]flatField, 0, len(order))
	for _, name := range order {
		if c := byName[name]; c.count == 1 {
			out = append(out, c.field)
		}
	}
	return out
}

// intModesByType mirrors gcfg's own table: these types take decimal and
// hexadecimal, and anything absent from it, including uintptr and any defined
// type such as `type Mode int`, also accepts octal. Without this a leading zero
// means one thing in a file and another in an environment variable.
//
// big.Int is listed for fidelity, but does not reach here today: it is parsed by
// the encoding.TextUnmarshaler branch, which infers the base itself. See the
// README's list of remaining divergences.
var intModesByType = map[reflect.Type]types.IntMode{
	reflect.TypeOf(int(0)):    types.Dec | types.Hex,
	reflect.TypeOf(int8(0)):   types.Dec | types.Hex,
	reflect.TypeOf(int16(0)):  types.Dec | types.Hex,
	reflect.TypeOf(int32(0)):  types.Dec | types.Hex,
	reflect.TypeOf(int64(0)):  types.Dec | types.Hex,
	reflect.TypeOf(uint(0)):   types.Dec | types.Hex,
	reflect.TypeOf(uint8(0)):  types.Dec | types.Hex,
	reflect.TypeOf(uint16(0)): types.Dec | types.Hex,
	reflect.TypeOf(uint32(0)): types.Dec | types.Hex,
	reflect.TypeOf(uint64(0)): types.Dec | types.Hex,
	reflect.TypeOf(big.Int{}): types.Dec | types.Hex,
}

// intModeDefault reports the integer bases to accept for t when the field does
// not say. Without this a leading zero means one thing in a file and another in
// an environment variable.
func intModeDefault(t reflect.Type) types.IntMode {
	if m, ok := intModesByType[t]; ok {
		return m
	}
	return types.Dec | types.Hex | types.Oct
}

// intModeFromTag reads gcfg's per-field override, as in `gcfg:"name,int=dho"`.
// It reports zero when the field does not set one.
func intModeFromTag(field reflect.StructField) types.IntMode {
	var m types.IntMode
	parts := strings.Split(field.Tag.Get("gcfg"), ",")
	for _, part := range parts[1:] {
		mode, ok := strings.CutPrefix(part, "int=")
		if !ok {
			continue
		}
		if strings.ContainsAny(mode, "dD") {
			m |= types.Dec
		}
		if strings.ContainsAny(mode, "hH") {
			m |= types.Hex
		}
		if strings.ContainsAny(mode, "oO") {
			m |= types.Oct
		}
	}
	return m
}

// setField applies the value of the environment variable called name to a
// single field. Slices append, matching gcfg's handling of a variable repeated
// in a file. An error names the variable.
func setField(f reflect.Value, name, val string, mode types.IntMode) error {
	newRef, err := valFromEnvVarWithMode(f.Type(), val, mode)
	if err != nil {
		return fmt.Errorf("environment variable %s: %w", name, err)
	}
	if f.Kind() == reflect.Slice {
		f.Set(reflect.AppendSlice(f, newRef))
	} else {
		f.Set(newRef)
	}
	return nil
}

// hasNamedSubsection reports whether the map-valued section sec holds a
// subsection other than the unnamed one.
func hasNamedSubsection(sec reflect.Value) bool {
	iter := sec.MapRange()
	for iter.Next() {
		if iter.Key().String() != "" {
			return true
		}
	}
	return false
}

func setGcfgWithEnvMap(ref reflect.Value, prefix string, env map[string]string) (Report, error) {
	refType := ref.Type()
	applied := make(map[string]bool)
	// sectionPrefixes holds, for each section, the prefix that a variable
	// naming it starts with.
	var sectionPrefixes []string
	// set is setField, and records the variable as applied.
	set := func(f reflect.Value, name, val string, mode types.IntMode) error {
		if err := setField(f, name, val, mode); err != nil {
			return err
		}
		applied[name] = true
		return nil
	}
	// Sections are flattened out of embedded structs for the same reason
	// their properties are: gcfg resolves a section name by promotion, so a
	// section declared on an embedded struct is readable from a file and
	// would otherwise be unreachable from the environment.
	for _, sf := range flatFields(refType) {
		sec := ref.FieldByIndex(sf.index)
		secStructField := refType.FieldByIndex(sf.index)
		secType := sec.Type()
		secPrefix := prefix + sf.name

		if !sec.CanSet() {
			continue
		}

		// Sections can be either structs or map[string]*struct.
		if k := sec.Kind(); k == reflect.Struct || k == reflect.Map {
			sectionPrefixes = append(sectionPrefixes, secPrefix+"_")
		}
		if sec.Kind() == reflect.Struct {
			for _, ff := range flatFields(secType) {
				f := sec.FieldByIndex(ff.index)
				if !ff.settable || !f.CanSet() {
					continue
				}
				name := secPrefix + "_" + ff.name
				val, found := env[name]
				if !found {
					continue
				}
				if err := set(f, name, val, ff.intMode); err != nil {
					return Report{}, err
				}
			}
			continue
		}
		if sec.Kind() == reflect.Map {
			subsecType := secType.Elem().Elem()
			// Fixed for the whole section, so it is resolved once
			// rather than per subsection key.
			subsecFields := flatFields(subsecType)
			// We don't know in advance what the subsections might
			// be named -- or if they will be present in the
			// existing map.
			matchingEnv := make(map[string]string)
			for e := range env {
				if !strings.HasPrefix(e, secPrefix+"_") {
					continue
				}
				newKey := strings.Replace(e, secPrefix+"_", "", 1)
				if newKey == "" {
					continue
				}
				matchingEnv[newKey] = env[e]
			}

			// First, handle overrides for existing keys in the map.
			iter := sec.MapRange()
			for iter.Next() {
				key := iter.Key().Interface().(string) + "_"
				if key == "_" {
					key = ""
				}
				subsec := iter.Value().Elem()
				for _, ff := range subsecFields {
					f := subsec.FieldByIndex(ff.index)
					envVar := key + ff.name
					if !ff.settable || !f.CanSet() {
						continue
					}
					val, found := matchingEnv[envVar]
					if !found {
						continue
					}
					delete(matchingEnv, envVar)
					if err := set(f, secPrefix+"_"+envVar, val, ff.intMode); err != nil {
						return Report{}, err
					}
				}
			}
			if len(matchingEnv) == 0 {
				continue
			}

			// Second, handle environment variables that will create
			// new subsections. We also need to account for when
			// there is a "default value" struct for these new
			// subsections.
			defaults := ref.FieldByName(
				"Default_" + secStructField.Name)
			if defaults == (reflect.Value{}) {
				defaults = reflect.Zero(subsecType)
			}
			// subsection returns the subsection named k, creating it
			// from the defaults if it does not exist yet.
			subsection := func(k string) reflect.Value {
				key := reflect.ValueOf(k)
				if sec.IsNil() {
					m := reflect.MakeMap(sec.Type())
					sec.Set(m)
				}
				f := sec.MapIndex(key)
				if f == (reflect.Value{}) {
					f = reflect.New(subsecType)
					f.Elem().Set(defaults)
					sec.SetMapIndex(key, f)
				}
				return f.Elem()
			}
			for _, ff := range subsecFields {
				if !ff.settable {
					continue
				}
				suf := "_" + ff.name
				for e, v := range matchingEnv {
					if !strings.HasSuffix(e, suf) {
						continue
					}
					// Trim, rather than replace the first match:
					// a key that itself contains the property's
					// name would otherwise lose the wrong part
					// of itself.
					k := strings.TrimSuffix(e, suf)
					if k == "" {
						// Only the unnamed pass may create the unnamed
						// subsection, from a name without the extra separator.
						continue
					}
					if err := set(subsection(k).FieldByIndex(ff.index), secPrefix+"_"+e, v, ff.intMode); err != nil {
						return Report{}, err
					}
					// TODO: Does this have any unfortunate
					// side-effects?
					delete(matchingEnv, e)
				}
			}

			// Third, a variable that names a property with no
			// subsection name sets the unnamed subsection, as a plain
			// [section] heading does in a file. This runs last so that
			// a variable the keyed pass resolved keeps that meaning.
			//
			// An unnamed subsection that already exists was filled by
			// the first pass. One is created only when the section has
			// no named subsection: beside named ones, the variable may
			// be meant for them, and a subsection built from the
			// defaults may be one the application rejects. Such a
			// variable is left unused.
			if hasNamedSubsection(sec) {
				continue
			}
			for _, ff := range subsecFields {
				if !ff.settable {
					continue
				}
				v, found := matchingEnv[ff.name]
				if !found {
					continue
				}
				if err := set(subsection("").FieldByIndex(ff.index), secPrefix+"_"+ff.name, v, ff.intMode); err != nil {
					return Report{}, err
				}
				delete(matchingEnv, ff.name)
			}

			continue
		}

		// Non-section fields do not cause gcfg to error, so we can
		// ignore them here as well.
	}

	var report Report
	for name := range applied {
		report.Applied = append(report.Applied, name)
	}
	slices.Sort(report.Applied)
	if prefix == "" {
		return report, nil
	}
	for name := range env {
		if applied[name] {
			continue
		}
		for _, p := range sectionPrefixes {
			if strings.HasPrefix(name, p) {
				report.Unused = append(report.Unused, name)
				break
			}
		}
	}
	slices.Sort(report.Unused)
	return report, nil
}

func valFromEnvVar(t reflect.Type, env string) (reflect.Value, error) {
	return valFromEnvVarWithMode(t, env, 0)
}

// valFromEnvVarWithMode converts env to a value of type t. A non-zero tagMode is
// the field's own `int=` override, which takes precedence over the default for
// the type being parsed. It is carried through pointers and slices unchanged, so
// that the default is resolved against the element type rather than the
// container's.
func valFromEnvVarWithMode(t reflect.Type, env string, tagMode types.IntMode) (reflect.Value, error) {
	kind := t.Kind()
	mode := func() types.IntMode {
		if tagMode != 0 {
			return tagMode
		}
		return intModeDefault(t)
	}

	// Try encoding.TextUnmarshaler first. We need to handle both values
	// that may have a method with a pointer receiver as well as pointers
	// themselves.
	if t.Kind() == reflect.Ptr {
		// In this case we replace the existing pointer with a new one.
		ptr := reflect.New(t.Elem())
		unmarshaller, ok := ptr.Interface().(encoding.TextUnmarshaler)
		if ok {
			// Slice types have to be unmarshalled per entry.
			if ptr.Elem().Kind() == reflect.Slice {
				parts := strings.Split(env, ",")
				for i := range parts {
					err := unmarshaller.UnmarshalText([]byte(parts[i]))
					// Stop unmarshalling and return on an error.
					if err != nil {
						return ptr, err
					}
				}
			} else {
				// Otherwise just unmarshal the env var directly.
				return ptr, unmarshaller.UnmarshalText([]byte(env))
			}
		}
	} else {
		ptr := reflect.New(t)
		unmarshaller, ok := ptr.Interface().(encoding.TextUnmarshaler)
		if ok {
			// Slice types have to be unmarshalled per entry.
			if t.Kind() == reflect.Slice {
				parts := strings.Split(env, ",")
				for i := range parts {
					err := unmarshaller.UnmarshalText([]byte(parts[i]))
					// Stop unmarshalling and return on an error.
					if err != nil {
						return ptr.Elem(), err
					}
				}
			} else {
				// Otherwise just unmarshal the env var directly.
				return ptr.Elem(), unmarshaller.UnmarshalText([]byte(env))
			}
		}
	}

	// A defined type such as `type Format string` has a basic kind, but a
	// value of its underlying type is not assignable to it, so every scalar
	// result below is converted to t before it is returned.
	switch t.Kind() {
	case reflect.Ptr:
		ref, err := valFromEnvVarWithMode(t.Elem(), env, tagMode)
		ptr := reflect.New(t.Elem())
		ptr.Elem().Set(ref)
		return ptr, err
	case reflect.String:
		return reflect.ValueOf(env).Convert(t), nil
	case reflect.Bool:
		// gcfg's boolean parser does not strip whitespace on its own.
		env = strings.ReplaceAll(env, " ", "")
		b, err := types.ParseBool(env)
		return reflect.ValueOf(b).Convert(t), err
	case reflect.Int:
		var i int
		err := types.ParseInt(&i, env, mode())
		return reflect.ValueOf(i).Convert(t), err
	case reflect.Int8:
		var i int8
		err := types.ParseInt(&i, env, mode())
		return reflect.ValueOf(i).Convert(t), err
	case reflect.Int16:
		var i int16
		err := types.ParseInt(&i, env, mode())
		return reflect.ValueOf(i).Convert(t), err
	case reflect.Int32:
		var i int32
		err := types.ParseInt(&i, env, mode())
		return reflect.ValueOf(i).Convert(t), err
	case reflect.Int64:
		var i int64
		err := types.ParseInt(&i, env, mode())
		return reflect.ValueOf(i).Convert(t), err
	case reflect.Uint:
		var i uint
		err := types.ParseInt(&i, env, mode())
		return reflect.ValueOf(i).Convert(t), err
	case reflect.Uint8:
		var i uint8
		err := types.ParseInt(&i, env, mode())
		return reflect.ValueOf(i).Convert(t), err
	case reflect.Uint16:
		var i uint16
		err := types.ParseInt(&i, env, mode())
		return reflect.ValueOf(i).Convert(t), err
	case reflect.Uint32:
		var i uint32
		err := types.ParseInt(&i, env, mode())
		return reflect.ValueOf(i).Convert(t), err
	case reflect.Uint64:
		var i uint64
		err := types.ParseInt(&i, env, mode())
		return reflect.ValueOf(i).Convert(t), err
	case reflect.Float32:
		var f float32
		err := types.ScanFully(&f, env, 'v')
		return reflect.ValueOf(f).Convert(t), err
	case reflect.Float64:
		var f float64
		err := types.ScanFully(&f, env, 'v')
		return reflect.ValueOf(f).Convert(t), err
	case reflect.Slice:
		parts := strings.Split(env, ",")
		out := reflect.MakeSlice(t, len(parts), len(parts))
		for i := range parts {
			elt, err := valFromEnvVarWithMode(t.Elem(), parts[i], tagMode)
			if err != nil {
				return reflect.Zero(t), err
			}
			out.Index(i).Set(elt)
		}
		return out, nil
	default:
		return reflect.Zero(t), fmt.Errorf("unsupported type: %s", kind)
	}
}
