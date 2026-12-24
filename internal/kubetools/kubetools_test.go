// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package kubetools

import (
	"slices"
	"testing"
)

func TestChildEnvDropsServerSecrets(t *testing.T) {
	allowed := []string{
		"PATH=/usr/bin", "HOME=/home/u", "USER=u", "LOGNAME=u", "TMPDIR=/tmp", "TMP=/tmp", "TEMP=/tmp",
		"SystemRoot=C:/Windows", "WINDIR=C:/Windows", "ComSpec=cmd.exe", "USERPROFILE=C:/Users/u",
		"APPDATA=Roaming", "LOCALAPPDATA=Local", "PATHEXT=.EXE",
		"LANG=C", "lc_all=C", "TERM=xterm", "TZ=UTC", "NO_COLOR=", "COLORTERM=truecolor",
		"XDG_CACHE_HOME=/cache", "xdg_config_home=/config",
		"HTTPS_PROXY=http://proxy:3128", "HTTP_PROXY=http://proxy:3128", "NO_PROXY=localhost",
		"https_proxy=http://proxy:8080", "SSL_CERT_FILE=/ca.pem", "SSL_CERT_DIR=/certs",
		"REQUESTS_CA_BUNDLE=/path/ca=cert.pem",
	}
	dropped := []string{
		"AWS_SECRET_ACCESS_KEY=s", "aws_access_key_id=k", "AWS_SESSION_TOKEN=t",
		"Aws_Secret_Access_Key=s", "AWS_ACCESS_KEY_ID=k", "aws_session_token=t",
		"LD_PRELOAD=lib.so", "GIT_ASKPASS=helper", "ALL_PROXY=p", "all_proxy=p",
		"OTHER_SECRET=s", "UNKNOWN=value", "PATH", "LC_ALL", "XDG_CACHE_HOME",
		"KUBECONFIG=/parent", "kubeconfig=/other",
		"EVO_TOKEN=t", "EVO_TEST_FAKE_KUBE=1",
		"CLOUDRU_KEY_ID=k",
		"CLOUDRU_SECRET=s",
		"CLOUDRU_S3_SECRET_KEY=s3",
		"cloudru_secret=s",
		"CloudRu_Key_Id=k",
		"EVO_MODULE_WS_TOKEN=t",
		"evo_module_secret=s",
		"EvO_ToKeN=t",
		"evolution_service_account_key_secret=es",
		"mcp_bearer_token=t",
		"KubeRC=on",
		"EVOLUTION_SERVICE_ACCOUNT_KEY_ID=ek",
		"EVOLUTION_SERVICE_ACCOUNT_KEY_SECRET=es",
		"EVOLUTION_PROJECT_ID=p",
		"MCP_BEARER_TOKEN=t",
		"KUBERC=/home/u/.kube/kuberc",
	}
	got := childEnv(slices.Concat(allowed, dropped))
	want := append(allowed, "KUBERC=off")
	if !slices.Equal(got, want) {
		t.Fatalf("childEnv = %v, want %v", got, want)
	}
	if got := childEnv(nil); !slices.Equal(got, []string{"KUBERC=off"}) {
		t.Fatalf("childEnv(nil) = %v, want only KUBERC=off", got)
	}
}
