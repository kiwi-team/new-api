// Package testutil provides shared fixtures for gateway tests.
package testutil

import (
	"strconv"
	"testing"

	"github.com/QuantumNous/new-api/common"
)

// SetLogOption temporarily overrides one option, preserving other test settings.
func SetLogOption(t testing.TB, option common.LogOption, enabled bool) {
	t.Helper()
	key := string(option)
	common.OptionMapRWMutex.Lock()
	wasNil := common.OptionMap == nil
	if wasNil {
		common.OptionMap = make(map[string]string)
	}
	previous, exists := common.OptionMap[key]
	common.OptionMap[key] = strconv.FormatBool(enabled)
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		defer common.OptionMapRWMutex.Unlock()
		if exists {
			common.OptionMap[key] = previous
		} else {
			delete(common.OptionMap, key)
			if wasNil && len(common.OptionMap) == 0 {
				common.OptionMap = nil
			}
		}
	})
}
