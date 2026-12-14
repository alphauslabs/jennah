package subcmds

import (
	"sort"
	"strconv"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// normalizeRequest checks a request file against the request message before it is
// decoded. It resolves every enum value to its full name, refusing one that names
// no value of its enum (fix-cli-request-enums), and refuses a key that is not a
// field of the message at that point.
//
// Request files are decoded with protojsonUnmarshal, whose DiscardUnknown exists
// for RESPONSES from a platform newer than this CLI. It also drops an enum NAME it
// does not recognize, so `type: insert` went out as OPERATION_TYPE_UNSPECIFIED and
// the platform answered that the operation "names no type": a missing value, when
// the caller had written a wrong one. Resolving the names here, before decoding,
// is what lets an unknown one be reported as what it is.
//
// The walk follows the request message's own descriptor rather than key names,
// which is what keeps it inside the "request file is not rewritten" rule: a field
// is found by the definition protojson decodes against, map KEYS are never read or
// changed (a row's columns are a map keyed by the tenant's own names), and
// well-known types are not entered, since their JSON forms are not field by field
// (a Struct is free-form JSON).
//
// A key the descriptor does not define is refused (fix-cli-request-unknown-fields),
// for the same reason as an unknown enum name: the decoder would drop it and send a
// request other than the one the file describes. A delete whose `where` is spelled
// `wher` would go out with no predicate and delete every row of its table. An
// unknown field is never sent either way, so refusing it loses nothing.
//
// name is the file as the caller named it, for the refusal.
func normalizeRequest(body map[string]any, md protoreflect.MessageDescriptor, name string) error {
	return walkEnumFields(body, md, "", name)
}

func walkEnumFields(obj map[string]any, md protoreflect.MessageDescriptor, path, name string) error {
	if strings.HasPrefix(string(md.FullName()), "google.protobuf.") {
		return nil
	}
	fields := md.Fields()
	// Sorted so a file with two bad values always reports the same one first.
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		fd := fields.ByName(protoreflect.Name(key))
		if fd == nil {
			fd = fields.ByJSONName(key)
		}
		at := key
		if path != "" {
			at = path + "." + key
		}
		if fd == nil {
			return unknownRequestField(md, key, at, name)
		}
		v := obj[key]
		switch {
		case fd.IsMap():
			m, ok := v.(map[string]any)
			if !ok {
				continue
			}
			mk := make([]string, 0, len(m))
			for k := range m {
				mk = append(mk, k)
			}
			sort.Strings(mk)
			for _, k := range mk {
				elemAt := at + "[" + strconv.Quote(k) + "]"
				nv, err := normalizeEnumElem(m[k], fd.MapValue(), elemAt, name)
				if err != nil {
					return err
				}
				m[k] = nv
			}
		case fd.IsList():
			list, ok := v.([]any)
			if !ok {
				continue
			}
			for i := range list {
				nv, err := normalizeEnumElem(list[i], fd, at+"["+strconv.Itoa(i)+"]", name)
				if err != nil {
					return err
				}
				list[i] = nv
			}
		default:
			nv, err := normalizeEnumElem(v, fd, at, name)
			if err != nil {
				return err
			}
			obj[key] = nv
		}
	}
	return nil
}

// normalizeEnumElem handles one singular value of fd's kind: an enum is resolved,
// a message is walked, anything else is returned untouched.
func normalizeEnumElem(v any, fd protoreflect.FieldDescriptor, at, name string) (any, error) {
	switch fd.Kind() {
	case protoreflect.EnumKind:
		s, ok := v.(string)
		if !ok {
			// A number or null decodes as it always has.
			return v, nil
		}
		full, ok := resolveEnumName(fd.Enum(), s)
		if !ok {
			return nil, refuse(ReasonUnknownEnumValue, "%s: %s is %q, which is not a value of %s; use one of: %s",
				name, at, s, fd.Enum().Name(), strings.Join(enumShortNames(fd.Enum()), ", "))
		}
		return full, nil
	case protoreflect.MessageKind, protoreflect.GroupKind:
		m, ok := v.(map[string]any)
		if !ok {
			return v, nil
		}
		return m, walkEnumFields(m, fd.Message(), at, name)
	}
	return v, nil
}

// resolveEnumName maps a written value to the enum's full value name: the exact
// full name, the full name in any case, or the short name (the full name without
// the prefix every value of the enum shares) in any case. The zero value is never
// offered as a short name: it means "not set", which is not what anyone writes on
// purpose, though its full name still passes through unchanged.
func resolveEnumName(ed protoreflect.EnumDescriptor, s string) (string, bool) {
	if ed.Values().ByName(protoreflect.Name(s)) != nil {
		return s, true
	}
	up := strings.ToUpper(strings.TrimSpace(s))
	if v := ed.Values().ByName(protoreflect.Name(up)); v != nil {
		return up, true
	}
	if v := ed.Values().ByName(protoreflect.Name(enumPrefix(ed) + up)); v != nil && v.Number() != 0 {
		return string(v.Name()), true
	}
	return "", false
}

// enumPrefix is the longest `_`-terminated prefix shared by every value name of
// the enum: OPERATION_TYPE_, OPERATOR_, JOIN_TYPE_, COLUMN_TYPE_, TURN_ROLE_.
func enumPrefix(ed protoreflect.EnumDescriptor) string {
	vs := ed.Values()
	if vs.Len() == 0 {
		return ""
	}
	prefix := string(vs.Get(0).Name())
	for i := 1; i < vs.Len(); i++ {
		n := string(vs.Get(i).Name())
		for !strings.HasPrefix(n, prefix) {
			prefix = prefix[:len(prefix)-1]
		}
	}
	if i := strings.LastIndexByte(prefix, '_'); i >= 0 {
		return prefix[:i+1]
	}
	return ""
}

// enumShortNames lists the accepted short names in declaration order, lowercased
// the way a caller would write them, without the zero value.
func enumShortNames(ed protoreflect.EnumDescriptor) []string {
	prefix := enumPrefix(ed)
	var out []string
	for i := 0; i < ed.Values().Len(); i++ {
		v := ed.Values().Get(i)
		if v.Number() == 0 {
			continue
		}
		out = append(out, strings.ToLower(strings.TrimPrefix(string(v.Name()), prefix)))
	}
	return out
}

// unknownRequestField refuses a key md does not define, naming where it is, the
// fields valid there, and the field the caller most likely meant.
func unknownRequestField(md protoreflect.MessageDescriptor, key, at, name string) error {
	fields := md.Fields()
	names := make([]string, 0, fields.Len())
	for i := 0; i < fields.Len(); i++ {
		names = append(names, string(fields.Get(i).Name()))
	}
	e := refuse(ReasonUnknownRequestField, "%s: %s is not a field of %s; it has: %s",
		name, at, md.Name(), strings.Join(names, ", "))
	if guess := closestField(key, names); guess != "" {
		e = e.withHint("did you mean %q?", guess)
	}
	return e
}

// closestField returns the one field the key most likely misspells: the only field
// within edit distance 2, or else the only field the key is a prefix of. Anything
// ambiguous returns "", since a wrong suggestion is worse than none. The key is
// compared in snake_case, since protojson accepts either spelling of a field.
func closestField(key string, names []string) string {
	k := strings.ToLower(snakeCase(key))
	var near, prefixed []string
	for _, n := range names {
		if editDistance(k, n) <= 2 {
			near = append(near, n)
		}
		if strings.HasPrefix(n, k) {
			prefixed = append(prefixed, n)
		}
	}
	switch {
	case len(near) == 1:
		return near[0]
	case len(near) == 0 && len(prefixed) == 1:
		return prefixed[0]
	}
	return ""
}

// snakeCase spells a lowerCamelCase key the way the proto field is named.
func snakeCase(s string) string {
	var b strings.Builder
	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte('_')
			}
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// editDistance is the Levenshtein distance between a and b.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
