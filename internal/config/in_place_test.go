package config

import "testing"

func TestInPlaceHostedTransportDefaults(t *testing.T) {
	env := &Env{values: map[string]string{KeyDeployMode: "saas", "SAKURA_IN_PLACE": "true"}}
	if !env.InPlaceSaaS() || env.MultiReplicaEnabled() || env.QABotExternal() {
		t.Fatal("original deployment must keep its single main and supervised QA bot")
	}
	env.values["SAKURA_IN_PLACE"] = "false"
	if env.InPlaceSaaS() || !env.MultiReplicaEnabled() || !env.QABotExternal() {
		t.Fatal("dedicated control plane must retain its separate process topology")
	}
}
