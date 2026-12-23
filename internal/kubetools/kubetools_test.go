// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package kubetools

import (
	"slices"
	"testing"
)

func TestChildEnvDropsServerSecrets(t *testing.T) {
	got := childEnv([]string{
		"PATH=/usr/bin",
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
		"HOME=/home/u",
		"HTTPS_PROXY=http://proxy:3128",
		"KUBERC=/home/u/.kube/kuberc",
	})
	// KUBERC=off: ~/.kube/kuberc (алиасы, значения флагов по умолчанию) не
	// меняет команды kubectl под evo; своё значение KUBERC не доходит
	// (релизный аудит, R-05).
	want := []string{"PATH=/usr/bin", "EVOLUTION_PROJECT_ID=p", "HOME=/home/u", "HTTPS_PROXY=http://proxy:3128", "KUBERC=off"}
	if !slices.Equal(got, want) {
		t.Fatalf("childEnv = %v, want %v", got, want)
	}
}
