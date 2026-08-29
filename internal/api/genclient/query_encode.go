package genclient

import (
	"net/http"
	"net/url"
	"reflect"

	"github.com/oapi-codegen/runtime"
)

type queryParam struct {
	Style   string
	Explode bool
	Name    string
	Value   any
	Type    string
	Format  string
}

func encodeQueryParams(q url.Values, params []queryParam) error {
	for _, p := range params {
		if err := encodeOneQueryParam(q, p); err != nil {
			return err
		}
	}
	return nil
}

func encodeOneQueryParam(q url.Values, p queryParam) error {
	if p.Value == nil {
		return nil
	}
	rv := reflect.ValueOf(p.Value)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	queryFrag, err := runtime.StyleParamWithOptions(p.Style, p.Explode, p.Name, rv.Interface(), runtime.StyleParamOptions{
		ParamLocation: runtime.ParamLocationQuery,
		Type:          p.Type,
		Format:        p.Format,
	})
	if err != nil {
		return err
	}
	parsed, err := url.ParseQuery(queryFrag)
	if err != nil {
		return err
	}
	for k, v := range parsed {
		for _, v2 := range v {
			q.Add(k, v2)
		}
	}
	return nil
}

type pathValue struct {
	Name  string
	Value any
}

func encodeSimplePaths(items ...pathValue) ([]string, error) {
	out := make([]string, len(items))
	for i, it := range items {
		s, err := runtime.StyleParamWithOptions("simple", false, it.Name, it.Value, runtime.StyleParamOptions{
			ParamLocation: runtime.ParamLocationPath,
			Type:          "string",
			Format:        "",
		})
		if err != nil {
			return nil, err
		}
		out[i] = s
	}
	return out, nil
}

func parseServerOperationURL(server, operationPath string) (*url.URL, error) {
	serverURL, err := url.Parse(server)
	if err != nil {
		return nil, err
	}
	if operationPath != "" && operationPath[0] == '/' {
		operationPath = "." + operationPath
	}
	return serverURL.Parse(operationPath)
}

func setSimpleHeader(req *http.Request, name string, value any) error {
	headerParam, err := runtime.StyleParamWithOptions("simple", false, name, value, runtime.StyleParamOptions{
		ParamLocation: runtime.ParamLocationHeader,
		Type:          "string",
		Format:        "",
	})
	if err != nil {
		return err
	}
	req.Header.Set(name, headerParam)
	return nil
}
