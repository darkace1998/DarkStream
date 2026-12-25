package configcheck

import (
	"os"
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	const locations = "scanner:\n  locations:\n    - id: a\n      root_path: /a\n"
	const simple = "scanner:\n  root_path: /a\n  output_base: /b\n"
	const yamlError = "YAML parsing error"
	tests := map[string]struct {
		configType, content string
		want                string // part of the expected problem, empty if valid
	}{
		"defaults may be left out":        {TypeMaster, simple, ""},
		"location":                        {TypeMaster, locations + "      output_base: /b\n", ""},
		"replacing needs no output_base":  {TypeMaster, locations + "      replace_source: true\n", ""},
		"location without output_base":    {TypeMaster, locations, "output_base is required"},
		"no scanner":                      {TypeMaster, "server:\n  port: 8080\n", "root_path or locations"},
		"api key without tls":             {TypeMaster, simple + "server:\n  api_key: k\n", "requires tls_cert"},
		"invalid port":                    {TypeMaster, simple + "server:\n  port: 70000\n", "server port"},
		"unknown field":                   {TypeMaster, simple + "bogus: 1\n", yamlError},
		"broken yaml":                     {TypeMaster, "server: [port: root_path:", yamlError},
		"wrong type":                      {TypeMaster, simple + "server:\n  port: abc\n", yamlError},
		"empty":                           {TypeMaster, " \n", "Empty"},
		"worker":                          {TypeWorker, "worker:\n  id: w\n  master_url: http://m\n", ""},
		"worker without id":               {TypeWorker, "worker:\n  master_url: http://m\n", "Worker ID"},
		"worker without master":           {TypeWorker, "worker:\n  id: w\n", "master_url"},
		"worker with invalid concurrency": {TypeWorker, "worker:\n  id: w\n  master_url: http://m\n  concurrency: -1\n", "concurrency"},
		"unknown type":                    {"other", simple, "Unknown configuration type"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := strings.Join(Validate(tc.configType, []byte(tc.content)), "; ")
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("Validate() = %q, want %q", got, tc.want)
			}
		})
	}
}

// The example files are what users start from.
func TestExampleConfigsAreValid(t *testing.T) {
	for _, configType := range []string{TypeMaster, TypeWorker} {
		content, err := os.ReadFile("../../video-converter-" + configType + "/config.yaml.example")
		if err != nil {
			t.Fatal(err)
		}
		if problems := Validate(configType, content); len(problems) != 0 {
			t.Errorf("%s example: %v", configType, problems)
		}
	}
}
