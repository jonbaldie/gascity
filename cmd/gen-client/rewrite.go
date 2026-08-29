package main

import (
	"fmt"
	"regexp"
	"strings"
)

var extractedTypeNames = []string{
	"AgentPatch",
	"AgentResponse",
	"MonitorFeedItemResponse",
	"OrderResponse",
	"SessionResponse",
	"WorkflowEventProjection",
	"EventPayload",
	"SessionStreamCommonEvent",
	"TypedEventStreamEnvelope",
	"TypedTaggedEventStreamEnvelope",
	"Client",
	"ClientWithResponses",
}

var (
	pathItemRe = regexp.MustCompile(
		`\tvar pathParam\d+ string\n\n` +
			`\tpathParam\d+, err = runtime\.StyleParamWithOptions\("simple", false, "([^"]+)", ([^,]+), ` +
			`runtime\.StyleParamOptions\{ParamLocation: runtime\.ParamLocationPath, Type: "string", Format: ""\}\)\n` +
			`\tif err != nil \{\n` +
			`\t\treturn nil, err\n` +
			`\t\}\n\n`,
	)
	comboRe = regexp.MustCompile(
		`(?:\tvar err error\n\n)?` +
			`(?P<paths>(?:\tvar pathParam\d+ string\n\n` +
			`\tpathParam\d+, err = runtime\.StyleParamWithOptions\("simple", false, "[^"]+", [^,]+, ` +
			`runtime\.StyleParamOptions\{ParamLocation: runtime\.ParamLocationPath, Type: "string", Format: ""\}\)\n` +
			`\tif err != nil \{\n` +
			`\t\treturn nil, err\n` +
			`\t\}\n\n)*)` +
			`\tserverURL, err := url\.Parse\(server\)\n` +
			`\tif err != nil \{\n` +
			`\t\treturn nil, err\n` +
			`\t\}\n\n` +
			`\toperationPath := (?:fmt\.Sprintf\("(?P<fmt>[^"]+)"(?P<args>(?:, [^)]+)*)\)|"(?P<lit>[^"]+)")\n` +
			`\tif operationPath\[0\] == '/' \{\n` +
			`\t\toperationPath = "\." \+ operationPath\n` +
			`\t\}\n\n` +
			`\tqueryURL, err := serverURL\.Parse\(operationPath\)\n` +
			`\tif err != nil \{\n` +
			`\t\treturn nil, err\n` +
			`\t\}\n`,
	)
	queryPtrRe = regexp.MustCompile(
		`\t\tif params\.(\w+) != nil \{\n\n` +
			`\t\t\tif queryFrag, err := runtime\.StyleParamWithOptions\(` +
			`"([^"]+)", (true|false), "([^"]+)", \*params\.\w+, ` +
			`runtime\.StyleParamOptions\{ParamLocation: runtime\.ParamLocationQuery, Type: "([^"]*)", Format: "([^"]*)"\}\); err != nil \{\n` +
			`\t\t\t\treturn nil, err\n` +
			`\t\t\t\} else if parsed, err := url\.ParseQuery\(queryFrag\); err != nil \{\n` +
			`\t\t\t\treturn nil, err\n` +
			`\t\t\t\} else \{\n` +
			`\t\t\t\tfor k, v := range parsed \{\n` +
			`\t\t\t\t\tfor _, v2 := range v \{\n` +
			`\t\t\t\t\t\tqueryValues\.Add\(k, v2\)\n` +
			`\t\t\t\t\t\}\n` +
			`\t\t\t\t\}\n` +
			`\t\t\t\}\n\n` +
			`\t\t\}\n`,
	)
	queryReqRe = regexp.MustCompile(
		`\t\tif queryFrag, err := runtime\.StyleParamWithOptions\(` +
			`"([^"]+)", (true|false), "([^"]+)", params\.(\w+), ` +
			`runtime\.StyleParamOptions\{ParamLocation: runtime\.ParamLocationQuery, Type: "([^"]*)", Format: "([^"]*)"\}\); err != nil \{\n` +
			`\t\t\treturn nil, err\n` +
			`\t\t\} else if parsed, err := url\.ParseQuery\(queryFrag\); err != nil \{\n` +
			`\t\t\treturn nil, err\n` +
			`\t\t\} else \{\n` +
			`\t\t\tfor k, v := range parsed \{\n` +
			`\t\t\t\tfor _, v2 := range v \{\n` +
			`\t\t\t\t\tqueryValues\.Add\(k, v2\)\n` +
			`\t\t\t\t\}\n` +
			`\t\t\t\}\n` +
			`\t\t\}\n`,
	)
	queryBlockRe = regexp.MustCompile(
		`(?s)\tif params != nil \{\n` +
			`\t\tqueryValues := queryURL\.Query\(\)\n\n` +
			`(.*?)` +
			`\t\tqueryURL\.RawQuery = queryValues\.Encode\(\)\n` +
			`\t\}`,
	)
	headerSimpleRe = regexp.MustCompile(
		`\tif params != nil \{\n\n` +
			`\t\tvar headerParam\d+ string\n\n` +
			`\t\theaderParam\d+, err = runtime\.StyleParamWithOptions\("simple", false, "([^"]+)", params\.(\w+), ` +
			`runtime\.StyleParamOptions\{ParamLocation: runtime\.ParamLocationHeader, Type: "string", Format: ""\}\)\n` +
			`\t\tif err != nil \{\n` +
			`\t\t\treturn nil, err\n` +
			`\t\t\}\n\n` +
			`\t\treq\.Header\.Set\("([^"]+)", headerParam\d+\)\n\n` +
			`\t\}\n`,
	)
	headerMixedRe = regexp.MustCompile(
		`\tif params != nil \{\n\n` +
			`\t\tvar headerParam0 string\n\n` +
			`\t\theaderParam0, err = runtime\.StyleParamWithOptions\("simple", false, "([^"]+)", params\.(\w+), ` +
			`runtime\.StyleParamOptions\{ParamLocation: runtime\.ParamLocationHeader, Type: "string", Format: ""\}\)\n` +
			`\t\tif err != nil \{\n` +
			`\t\t\treturn nil, err\n` +
			`\t\t\}\n\n` +
			`\t\treq\.Header\.Set\("([^"]+)", headerParam0\)\n\n` +
			`\t\tif params\.(\w+) != nil \{\n` +
			`\t\t\tvar headerParam1 string\n\n` +
			`\t\t\theaderParam1, err = runtime\.StyleParamWithOptions\("simple", false, "([^"]+)", \*params\.\w+, ` +
			`runtime\.StyleParamOptions\{ParamLocation: runtime\.ParamLocationHeader, Type: "string", Format: ""\}\)\n` +
			`\t\t\tif err != nil \{\n` +
			`\t\t\t\treturn nil, err\n` +
			`\t\t\t\}\n\n` +
			`\t\t\treq\.Header\.Set\("([^"]+)", headerParam1\)\n` +
			`\t\t\}\n\n` +
			`\t\}\n`,
	)
	headerOptRe = regexp.MustCompile(
		`\tif params != nil \{\n\n` +
			`\t\tif params\.(\w+) != nil \{\n` +
			`\t\t\tvar headerParam0 string\n\n` +
			`\t\t\theaderParam0, err = runtime\.StyleParamWithOptions\("simple", false, "([^"]+)", \*params\.\w+, ` +
			`runtime\.StyleParamOptions\{ParamLocation: runtime\.ParamLocationHeader, Type: "string", Format: ""\}\)\n` +
			`\t\t\tif err != nil \{\n` +
			`\t\t\t\treturn nil, err\n` +
			`\t\t\t\}\n\n` +
			`\t\t\treq\.Header\.Set\("([^"]+)", headerParam0\)\n` +
			`\t\t\}\n\n` +
			`\t\}\n`,
	)
	valueByDiscRe = regexp.MustCompile(
		`(?s)func \(t (\w+)\) ValueByDiscriminator\(\) \(interface\{\}, error\) \{\n` +
			`\tdiscriminator, err := t\.Discriminator\(\)\n` +
			`\tif err != nil \{\n` +
			`\t\treturn nil, err\n` +
			`\t\}\n` +
			`\tswitch discriminator \{\n` +
			`(.*?)\t\}\n\}`,
	)
	discCaseRe = regexp.MustCompile(`\tcase "([^"]+)":\n\t\treturn t\.(\w+)\(\)\n`)
)

func rewriteGeneratedClient(src string) string {
	src = rewriteValueByDiscriminator(src)
	src = rewritePathAndURL(src)
	src = rewriteQueryBlocks(src)
	src = rewriteHeaders(src)
	src = stripExtractedTypes(src)
	return src
}

func rewritePathAndURL(src string) string {
	return comboRe.ReplaceAllStringFunc(src, func(block string) string {
		m := comboRe.FindStringSubmatch(block)
		if m == nil {
			return block
		}
		names := comboRe.SubexpNames()
		fields := map[string]string{}
		for i, name := range names {
			if name != "" {
				fields[name] = m[i]
			}
		}
		items := pathItemRe.FindAllStringSubmatch(fields["paths"], -1)
		op := fields["fmt"]
		if op == "" {
			op = fields["lit"]
		}
		if len(items) == 0 {
			return "\tqueryURL, err := parseServerOperationURL(server, \"" + op + "\")\n" +
				"\tif err != nil {\n" +
				"\t\treturn nil, err\n" +
				"\t}\n"
		}
		var b strings.Builder
		b.WriteString("\tpathParams, err := encodeSimplePaths(\n")
		for _, it := range items {
			fmt.Fprintf(&b, "\t\tpathValue{Name: %q, Value: %s},\n", it[1], it[2])
		}
		b.WriteString("\t)\n")
		b.WriteString("\tif err != nil {\n\t\treturn nil, err\n\t}\n")
		args := make([]string, len(items))
		for i := range items {
			args[i] = fmt.Sprintf("pathParams[%d]", i)
		}
		fmt.Fprintf(&b, "\tqueryURL, err := parseServerOperationURL(server, fmt.Sprintf(%q, %s))\n", op, strings.Join(args, ", "))
		b.WriteString("\tif err != nil {\n\t\treturn nil, err\n\t}\n")
		return b.String()
	})
}

func rewriteQueryBlocks(src string) string {
	return queryBlockRe.ReplaceAllStringFunc(src, func(block string) string {
		m := queryBlockRe.FindStringSubmatch(block)
		if m == nil {
			return block
		}
		body := m[1]
		var items [][6]string
		body = queryPtrRe.ReplaceAllStringFunc(body, func(item string) string {
			sm := queryPtrRe.FindStringSubmatch(item)
			if sm == nil {
				return item
			}
			items = append(items, [6]string{sm[2], sm[3], sm[4], sm[1], sm[5], sm[6]})
			return ""
		})
		body = queryReqRe.ReplaceAllStringFunc(body, func(item string) string {
			sm := queryReqRe.FindStringSubmatch(item)
			if sm == nil {
				return item
			}
			items = append(items, [6]string{sm[1], sm[2], sm[3], sm[4], sm[5], sm[6]})
			return ""
		})
		if strings.TrimSpace(body) != "" || len(items) == 0 {
			return block
		}
		var b strings.Builder
		b.WriteString("\tif params != nil {\n")
		b.WriteString("\t\tqueryValues := queryURL.Query()\n")
		b.WriteString("\t\tif err := encodeQueryParams(queryValues, []queryParam{\n")
		for _, it := range items {
			fmt.Fprintf(&b, "\t\t\t{Style: %q, Explode: %s, Name: %q, Value: params.%s, Type: %q, Format: %q},\n",
				it[0], it[1], it[2], it[3], it[4], it[5])
		}
		b.WriteString("\t\t}); err != nil {\n")
		b.WriteString("\t\t\treturn nil, err\n")
		b.WriteString("\t\t}\n")
		b.WriteString("\t\tqueryURL.RawQuery = queryValues.Encode()\n")
		b.WriteString("\t}")
		return b.String()
	})
}

func rewriteHeaders(src string) string {
	src = headerMixedRe.ReplaceAllString(src,
		"\tif params != nil {\n"+
			"\t\tif err := setSimpleHeader(req, \"$3\", params.$2); err != nil {\n"+
			"\t\t\treturn nil, err\n"+
			"\t\t}\n"+
			"\t\tif params.$4 != nil {\n"+
			"\t\t\tif err := setSimpleHeader(req, \"$6\", *params.$4); err != nil {\n"+
			"\t\t\t\treturn nil, err\n"+
			"\t\t\t}\n"+
			"\t\t}\n"+
			"\t}\n")
	src = headerOptRe.ReplaceAllString(src,
		"\tif params != nil {\n"+
			"\t\tif params.$1 != nil {\n"+
			"\t\t\tif err := setSimpleHeader(req, \"$3\", *params.$1); err != nil {\n"+
			"\t\t\t\treturn nil, err\n"+
			"\t\t\t}\n"+
			"\t\t}\n"+
			"\t}\n")
	src = headerSimpleRe.ReplaceAllString(src,
		"\tif params != nil {\n"+
			"\t\tif err := setSimpleHeader(req, \"$3\", params.$2); err != nil {\n"+
			"\t\t\treturn nil, err\n"+
			"\t\t}\n"+
			"\t}\n")
	return src
}

func rewriteValueByDiscriminator(src string) string {
	return valueByDiscRe.ReplaceAllStringFunc(src, splitValueByDiscriminator)
}

func splitValueByDiscriminator(block string) string {
	m := valueByDiscRe.FindStringSubmatch(block)
	if m == nil {
		return block
	}
	helpers, calls := discHelperChunks(m[1], discCaseRe.FindAllStringSubmatch(m[2], -1))
	var b strings.Builder
	fmt.Fprintf(&b, "func (t %s) ValueByDiscriminator() (interface{}, error) {\n", m[1])
	b.WriteString("\tdiscriminator, err := t.Discriminator()\n")
	b.WriteString("\tif err != nil {\n\t\treturn nil, err\n\t}\n")
	b.WriteString(strings.Join(calls, "\n"))
	b.WriteString("\n\treturn nil, errors.New(\"unknown discriminator value: \" + discriminator)\n}")
	b.WriteString("\n\n")
	b.WriteString(strings.Join(helpers, "\n\n"))
	return b.String()
}

func discHelperChunks(recv string, cases [][]string) (helpers, calls []string) {
	const chunk = 8
	nCases := len(cases)
	for i := 0; i < nCases; i += chunk {
		end := i + chunk
		if end > nCases {
			end = nCases
		}
		name := fmt.Sprintf("valueByDiscriminator%d", i/chunk+1)
		helpers = append(helpers, renderDiscHelper(recv, name, cases[i:end]))
		calls = append(calls, fmt.Sprintf("\tif v, err, found := t.%s(discriminator); found {\n\t\treturn v, err\n\t}", name))
	}
	return helpers, calls
}

func renderDiscHelper(recv, name string, cases [][]string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "func (t %s) %s(discriminator string) (interface{}, error, bool) {\n", recv, name)
	b.WriteString("\tswitch discriminator {\n")
	for _, c := range cases {
		fmt.Fprintf(&b, "\tcase %q:\n", c[1])
		fmt.Fprintf(&b, "\t\tv, err := t.%s()\n", c[2])
		b.WriteString("\t\treturn v, err, true\n")
	}
	b.WriteString("\tdefault:\n")
	b.WriteString("\t\treturn nil, nil, false\n")
	b.WriteString("\t}\n}")
	return b.String()
}

func stripExtractedTypes(src string) string {
	for _, name := range extractedTypeNames {
		src = stripNamedStruct(src, name)
	}
	return src
}

func stripNamedStruct(src, name string) string {
	idx := strings.Index(src, "type "+name+" struct {")
	if idx < 0 {
		return src
	}
	start := commentBlockStart(src, idx)
	end, ok := structLiteralEnd(src, idx+strings.Index(src[idx:], "{"))
	if !ok {
		return src
	}
	srcLen := len(src)
	if end < srcLen && src[end] == '\n' {
		end++
	}
	return src[:start] + src[end:]
}

func commentBlockStart(src string, typeIdx int) int {
	start := typeIdx
	for start > 0 {
		prev := strings.LastIndex(src[:start], "\n")
		if prev < 0 {
			return start
		}
		line := strings.TrimSpace(src[prev+1 : start])
		if !strings.HasPrefix(line, "//") && line != "" {
			return start
		}
		start = prev + 1
		if prev == 0 {
			return 0
		}
	}
	return start
}

func structLiteralEnd(src string, bracePos int) (int, bool) {
	n := len(src)
	depth := 0
	inStr := byte(0)
	escape := false
	for p := bracePos; p < n; p++ {
		c := src[p]
		if inStr != 0 {
			inStr, escape = stepString(inStr, escape, c)
			continue
		}
		if c == '"' || c == '`' {
			inStr = c
			continue
		}
		if c == '{' {
			depth++
			continue
		}
		if c != '}' {
			continue
		}
		depth--
		if depth == 0 {
			return p + 1, true
		}
	}
	return 0, false
}

func stepString(inStr byte, escape bool, c byte) (byte, bool) {
	if escape {
		return inStr, false
	}
	if c == '\\' {
		return inStr, true
	}
	if c == inStr {
		return 0, false
	}
	return inStr, false
}
