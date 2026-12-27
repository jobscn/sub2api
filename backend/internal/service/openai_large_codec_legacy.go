//go:build !goexperiment.jsonv2

package service

func decodeOpenAIRequestMap(data []byte, dst *map[string]any) error {
	return decodeOpenAIJSONUseNumber(data, dst)
}
