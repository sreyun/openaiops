package main

import "testing"

func TestScanSensitive(t *testing.T) {
	if hits := scanSensitive(`{"api_key":"sk-abcdefghijklmnopqrstuvwxyz123456"}`, nil); len(hits) == 0 {
		t.Error("应命中 LLM 密钥/凭据字段")
	}
	if hits := scanSensitive("我的身份证是 11010119900307391X 请记住", nil); len(hits) == 0 {
		t.Error("应命中身份证号")
	}
	if hits := scanSensitive("联系电话 13800138000 谢谢", nil); len(hits) == 0 {
		t.Error("应命中手机号")
	}
	if hits := scanSensitive("这是公司绝密项目文档", []string{"绝密"}); len(hits) == 0 {
		t.Error("应命中自定义关键词")
	}
	if hits := scanSensitive("hello world 普通闲聊没有敏感信息", nil); len(hits) != 0 {
		t.Errorf("普通文本不应命中: %v", hits)
	}
	if sensitiveSeverity([]string{"LLM/OpenAI 密钥"}) != "critical" {
		t.Error("密钥外泄应 critical")
	}
	if sensitiveSeverity([]string{"手机号"}) != "warning" {
		t.Error("PII 手机号应 warning")
	}
}

// "sk-" 规则曾没有左边界：task-/disk-/risk-/flask- 加一段长连字符单词就被标成
// "LLM/OpenAI 密钥"，sensitiveSeverity 判 critical，进而开事件、呼值班。
func TestOpenAIKeyRuleNoHyphenatedWordFalsePositives(t *testing.T) {
	const label = "LLM/OpenAI 密钥"
	has := func(hits []string) bool {
		for _, h := range hits {
			if h == label {
				return true
			}
		}
		return false
	}
	for _, benign := range []string{
		`{"name":"task-scheduler-configuration-v2"}`,
		`kubectl apply -f flask-deployment-production-01.yaml`,
		`risk-assessment-for-production-rollout`,
		`/dev/disk-by-uuid-aaaabbbbccccddddeeee`,
		`kiosk-mode-enabled-for-all-terminals-now`,
		`see sk-learn-preprocessing-pipeline-docs`, // 全是字母的连字符词，不是随机密钥
	} {
		if hits := scanSensitive(benign, nil); has(hits) {
			t.Errorf("benign text flagged as an LLM key: %q → %v", benign, hits)
		}
	}
	for _, key := range []string{
		`OPENAI_API_KEY=sk-abcdefghijklmnopqrstuvwxyz123456`,
		`Authorization: Bearer sk-proj-Ab3dEf6hIj9kLm2nOp5qRs8tUv1wXy4z`,
		`"key": "sk-ant-api03-AbCdEf0123456789GhIjKlMnOpQrSt-_xyz"`,
		`sk-svcacct-ZZ9yy8xx7ww6vv5uu4tt3ss2rr1qq0`,
		`token sk-4f3c2b1a0e9d8c7b6a5f4e3d2c1b0a9f`,
	} {
		if hits := scanSensitive(key, nil); !has(hits) {
			t.Errorf("real key format not detected: %q → %v", key, hits)
		}
	}
}

func TestShouldAlertContent(t *testing.T) {
	if !shouldAlertContent("kA", 1000) {
		t.Error("首次应告警")
	}
	if shouldAlertContent("kA", 1100) {
		t.Error("窗口内同键应去重(不告警)")
	}
	if !shouldAlertContent("kA", 1000+contentAlertWindowSec+1) {
		t.Error("过窗后应可再告警")
	}
	if !shouldAlertContent("kB", 1100) {
		t.Error("不同键应各自告警")
	}
}
