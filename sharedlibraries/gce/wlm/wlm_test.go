/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package wlm

import (
	"strings"
	"testing"

	"google.golang.org/api/option"
	"github.com/GoogleCloudPlatform/workloadagentplatform/sharedlibraries/gce/metadataserver"
)

func TestValidateEndpoint(t *testing.T) {
	tests := []struct {
		name           string
		universeDomain string
		endpoint       string
		wantErr        bool
	}{
		{
			name:     "DefaultProdWithSlash",
			endpoint: "https://workloadmanager-datawarehouse.googleapis.com/",
		},
		{
			name:     "DefaultProdWithoutSlash",
			endpoint: "https://workloadmanager-datawarehouse.googleapis.com",
		},
		{
			name:     "ExplicitPort443",
			endpoint: "https://workloadmanager-datawarehouse.googleapis.com:443/",
		},
		{
			name:     "AutopushSandbox",
			endpoint: "https://autopush-workloadmanager-datawarehouse.sandbox.googleapis.com",
		},
		{
			name:     "MixedCaseHostAndScheme",
			endpoint: "HTTPS://WorkloadManager-DataWarehouse.GoogleAPIs.com/",
		},
		{
			name:           "TPCUniverseDomain",
			universeDomain: "apis-berlin-build0.goog",
			endpoint:       "https://workloadmanager-datawarehouse.apis-berlin-build0.goog/",
		},
		{
			name:           "TPCRejectsDefaultUniverseHost",
			universeDomain: "apis-berlin-build0.goog",
			endpoint:       "https://workloadmanager-datawarehouse.googleapis.com/",
			wantErr:        true,
		},
		{
			name:     "RejectHTTP",
			endpoint: "http://workloadmanager-datawarehouse.googleapis.com/",
			wantErr:  true,
		},
		{
			name:     "RejectExternalHost",
			endpoint: "https://attacker.example.com/",
			wantErr:  true,
		},
		{
			name:     "RejectSuffixSpoof",
			endpoint: "https://evilgoogleapis.com/",
			wantErr:  true,
		},
		{
			name:     "RejectBareDomain",
			endpoint: "https://googleapis.com/",
			wantErr:  true,
		},
		{
			name:     "RejectLeadingDot",
			endpoint: "https://.googleapis.com/",
			wantErr:  true,
		},
		{
			name:     "RejectDoubleDot",
			endpoint: "https://a..googleapis.com/",
			wantErr:  true,
		},
		{
			name:     "RejectTrailingDot",
			endpoint: "https://workloadmanager-datawarehouse.googleapis.com./",
			wantErr:  true,
		},
		{
			name:     "RejectUserinfo",
			endpoint: "https://user:pass@workloadmanager-datawarehouse.googleapis.com/",
			wantErr:  true,
		},
		{
			name:     "RejectNon443Port",
			endpoint: "https://workloadmanager-datawarehouse.googleapis.com:8443/",
			wantErr:  true,
		},
		{
			name:     "RejectQuery",
			endpoint: "https://workloadmanager-datawarehouse.googleapis.com/?foo=bar",
			wantErr:  true,
		},
		{
			name:     "RejectEmptyQuery",
			endpoint: "https://workloadmanager-datawarehouse.googleapis.com/?",
			wantErr:  true,
		},
		{
			name:     "RejectTrailingColonHost",
			endpoint: "https://workloadmanager-datawarehouse.googleapis.com:/",
			wantErr:  true,
		},
		{
			name:     "RejectBracketedHostname",
			endpoint: "https://[workloadmanager-datawarehouse.googleapis.com]/",
			wantErr:  true,
		},
		{
			name:           "RejectInvalidUniverseDomain",
			universeDomain: ".googleapis.com",
			endpoint:       "https://workloadmanager-datawarehouse.googleapis.com/",
			wantErr:        true,
		},
		{
			name:     "RejectFragment",
			endpoint: "https://workloadmanager-datawarehouse.googleapis.com/#frag",
			wantErr:  true,
		},
		{
			name:     "RejectOpaqueURL",
			endpoint: "https:workloadmanager-datawarehouse.googleapis.com",
			wantErr:  true,
		},
		{
			name:     "RejectInvalidLabelHyphen",
			endpoint: "https://-bad.googleapis.com/",
			wantErr:  true,
		},
		{
			name:     "RejectInvalidHostnameChar",
			endpoint: "https://bad_host.googleapis.com/",
			wantErr:  true,
		},
		{
			name:     "RejectEmpty",
			endpoint: "",
			wantErr:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(metadataserver.UniverseDomainEnvVar, tc.universeDomain)
			err := validateEndpoint(tc.endpoint)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("validateEndpoint(%q) err = %v, wantErr = %v", tc.endpoint, err, tc.wantErr)
			}
		})
	}
}

func TestValidateEndpoint_RedactsSensitiveParts(t *testing.T) {
	t.Setenv(metadataserver.UniverseDomainEnvVar, "")
	const secret = "supersecret-token-value"
	cases := []struct {
		name     string
		endpoint string
	}{
		{
			name:     "Userinfo",
			endpoint: "https://user:" + secret + "@workloadmanager-datawarehouse.googleapis.com/",
		},
		{
			name:     "Query",
			endpoint: "https://workloadmanager-datawarehouse.googleapis.com/?token=" + secret,
		},
		{
			name:     "Fragment",
			endpoint: "https://workloadmanager-datawarehouse.googleapis.com/#" + secret,
		},
		{
			name:     "Opaque",
			endpoint: "https:" + secret + "@workloadmanager-datawarehouse.googleapis.com",
		},
		{
			name:     "ParseError",
			endpoint: "https://user:" + secret + "@bad\x7fhost.googleapis.com/",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateEndpoint(tc.endpoint)
			if err == nil {
				t.Fatalf("validateEndpoint(%q) = nil, want error", tc.endpoint)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("validateEndpoint(%q) error = %q, must not contain sensitive value", tc.endpoint, err.Error())
			}
		})
	}
}

func TestNewWLMClient_RejectsInvalidEndpoint(t *testing.T) {
	t.Setenv(metadataserver.UniverseDomainEnvVar, "")
	endpoint := "https://attacker.example.com/"
	if _, err := NewWLMClient(t.Context(), endpoint); err == nil {
		t.Errorf("NewWLMClient(ctx, %q) = nil, want error", endpoint)
	}
}

func TestNewService_EndpointValidation(t *testing.T) {
	t.Setenv(metadataserver.UniverseDomainEnvVar, "")
	ctx := t.Context()

	invalidEndpoint := "https://attacker.example.com/"
	if _, err := NewService(ctx, option.WithoutAuthentication(), option.WithEndpoint(invalidEndpoint)); err == nil {
		t.Errorf("NewService(ctx, WithEndpoint(%q)) = nil, want error", invalidEndpoint)
	}

	validEndpoint := "https://autopush-workloadmanager-datawarehouse.sandbox.googleapis.com/"
	svc, err := NewService(ctx, option.WithoutAuthentication(), option.WithEndpoint(validEndpoint))
	if err != nil {
		t.Fatalf("NewService(ctx, WithEndpoint(%q)) = %v, want nil error", validEndpoint, err)
	}
	if svc == nil || svc.BasePath != validEndpoint {
		t.Errorf("NewService(ctx, WithEndpoint(%q)) = %+v, want non-nil service with BasePath %q", validEndpoint, svc, validEndpoint)
	}
}
