package responses

import (
	"strconv"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/looplj/axonhub/llm/transformer/shared"
)

// Old conversations can contain effort updates that their new model no longer
// accepts. Keep item order and unknown fields while applying the same effort
// migration as the request-level setting after raw control items are merged.
func normalizeGPT6ResponsesBody(model string, body, sourceBody []byte) ([]byte, error) {
	if !shared.IsGPT6Model(model) {
		return body, nil
	}
	astra := shared.IsGPT63Astra(model)
	if astra {
		var err error
		body, err = migrateAstraSettings(body, "", gjson.GetBytes(body, "reasoning"), gjson.GetBytes(body, "service_tier"))
		if err != nil {
			return nil, err
		}
	}
	for index, item := range gjson.GetBytes(body, "input").Array() {
		if item.Get("type").String() != "configuration_update" {
			continue
		}
		prefix := "input." + strconv.Itoa(index) + "."
		if astra {
			var err error
			body, err = migrateAstraSettings(body, prefix, item.Get("reasoning"), item.Get("service_tier"))
			if err != nil {
				return nil, err
			}
			if item.Get("reasoning.experimental.persistent").IsObject() {
				continue
			}
		}
		effort := item.Get("reasoning.effort")
		if effort.Type != gjson.String {
			continue
		}
		normalized := shared.NormalizeGPT6Effort(model, effort.String())
		if normalized == effort.String() {
			continue
		}
		updated, err := sjson.SetBytes(body, prefix+"reasoning.effort", normalized)
		if err != nil {
			return nil, err
		}
		body = updated
	}
	if shared.UsesGPT62Contract(model) {
		return migrateGPT62CacheRetention(body, sourceBody)
	}
	return body, nil
}

// Apply only the settings made incompatible by the model switch. Historical
// tool payloads and arbitrary fields outside configuration updates stay intact.
func migrateAstraSettings(body []byte, prefix string, reasoning, tier gjson.Result) ([]byte, error) {
	var err error
	if reasoning.Get("mode").String() == "pro" {
		body, err = sjson.DeleteBytes(body, prefix+"reasoning.mode")
		if err != nil {
			return nil, err
		}
	}
	if reasoning.Get("effort").Exists() && reasoning.Get("experimental.persistent").IsObject() {
		body, err = sjson.DeleteBytes(body, prefix+"reasoning.effort")
		if err != nil {
			return nil, err
		}
	}
	if tier.String() == "ultrafast" {
		return sjson.SetBytes(body, prefix+"service_tier", "fast")
	}
	return body, nil
}

func migrateGPT62CacheRetention(body, sourceBody []byte) ([]byte, error) {
	const field = "prompt_cache_retention"

	retention := gjson.GetBytes(body, field)
	if retention.Exists() {
		updated, err := sjson.DeleteBytes(body, field)
		if err != nil {
			return nil, err
		}
		body = updated
	} else {
		retention = gjson.GetBytes(sourceBody, field)
	}
	if retention.String() != "" && gjson.GetBytes(body, "prompt_cache_options.ttl").String() == "" {
		return sjson.SetBytes(body, "prompt_cache_options.ttl", "30m")
	}
	return body, nil
}
