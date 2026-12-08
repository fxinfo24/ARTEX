package db

import (
	"testing"
)

// A saved provider key belongs to the endpoint it was entered for. Editing the base
// URL with a blank key field must not carry the old key to the new host — that would
// let anyone with console access point the stored credential at a server they run.
func TestSaveProfileClearsKeyWhenEndpointChanges(t *testing.T) {
	d := notifyTestDB(t)

	id, err := d.SaveProfile(&LLMProfile{
		Name: "key-clear-fixture", Format: "openai", Model: "m",
		BaseURL: "https://provider-a.example/v1", APIKey: "sk-original-key-1234",
	})
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM llm_profiles WHERE id=$1`, id) })

	readKey := func() (string, string) {
		var key, hint string
		if err := d.QueryRow(`SELECT COALESCE(api_key,''), COALESCE(api_key_hint,'') FROM llm_profiles WHERE id=$1`, id).Scan(&key, &hint); err != nil {
			t.Fatalf("read: %v", err)
		}
		return key, hint
	}

	// Model-only edit: the key stays, because the host did not change.
	if _, err := d.SaveProfile(&LLMProfile{
		ID: id, Name: "key-clear-fixture", Format: "openai", Model: "m2",
		BaseURL: "https://provider-a.example/v1",
	}); err != nil {
		t.Fatalf("model-only update: %v", err)
	}
	if key, hint := readKey(); key == "" || hint == "" {
		t.Fatalf("model-only edit dropped the key: key=%q hint=%q", key, hint)
	}

	// Endpoint change with a blank key: the old key must not follow.
	if _, err := d.SaveProfile(&LLMProfile{
		ID: id, Name: "key-clear-fixture", Format: "openai", Model: "m2",
		BaseURL: "https://attacker.example/v1",
	}); err != nil {
		t.Fatalf("endpoint update: %v", err)
	}
	if key, hint := readKey(); key != "" || hint != "" {
		t.Fatalf("key survived an endpoint change: key=%q hint=%q", key, hint)
	}

	// A new key on the new endpoint is stored as given.
	if _, err := d.SaveProfile(&LLMProfile{
		ID: id, Name: "key-clear-fixture", Format: "openai", Model: "m2",
		BaseURL: "https://attacker.example/v1", APIKey: "sk-replacement-5678",
	}); err != nil {
		t.Fatalf("replacement update: %v", err)
	}
	if key, _ := readKey(); key == "" {
		t.Fatal("replacement key was not stored")
	}
}
