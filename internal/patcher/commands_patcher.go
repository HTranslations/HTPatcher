package patcher

import (
	"encoding/json"
	"fmt"
	"htpatcher/internal/domain"
	"htpatcher/internal/domain/rpgmaker"
	"htpatcher/internal/util"
	"slices"
	"strings"

	lua "github.com/yuin/gopher-lua"
)

// patchVariableValue handles translation of variable assignment values
// Supports double-quoted strings, single-quoted strings, and single-quoted JSON arrays
// Whitespace around the quoted value (e.g. " 'text'") is kept as it is
func patchVariableValue(value string, dictionary map[string]string, keyMode string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == value {
		return patchQuotedVariableValue(value, dictionary, keyMode)
	}
	start := strings.Index(value, trimmed)
	patched := patchQuotedVariableValue(trimmed, dictionary, keyMode)
	if patched == trimmed {
		return value
	}
	return value[:start] + patched + value[start+len(trimmed):]
}

func patchQuotedVariableValue(value string, dictionary map[string]string, keyMode string) string {
	// Handle double-quoted strings: "text"
	if strings.HasPrefix(value, "\"") && strings.HasSuffix(value, "\"") {
		s := value[1 : len(value)-1]
		if translation, ok := util.DictLookup(dictionary, keyMode, "variable_value", s); ok {
			return "\"" + translation + "\""
		}
		return value
	}

	// Handle double-quoted strings with semicolon: "text";
	if strings.HasPrefix(value, "\"") && strings.HasSuffix(value, "\";") {
		s := value[1 : len(value)-2]
		if translation, ok := util.DictLookup(dictionary, keyMode, "variable_value", s); ok {
			return "\"" + translation + "\";"
		}
		return value
	}

	// Handle single-quoted strings: 'text' or '[...]'
	if strings.HasPrefix(value, "'") && strings.HasSuffix(value, "'") {
		s := value[1 : len(value)-1]

		// Check if it's a JSON array: '[...]'
		if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
			var jsonArray []any
			if err := json.Unmarshal([]byte(s), &jsonArray); err == nil {
				newArray := make([]any, 0, len(jsonArray))
				for _, item := range jsonArray {
					if str, ok := item.(string); ok {
						if translation, ok := util.DictLookup(dictionary, keyMode, "variable_value", str); ok {
							newArray = append(newArray, translation)
						} else {
							newArray = append(newArray, str)
						}
					} else {
						newArray = append(newArray, item)
					}
				}
				if jsonBytes, err := json.Marshal(newArray); err == nil {
					return "'" + string(jsonBytes) + "'"
				}
			}
			return value
		}

		// Regular single-quoted string
		if translation, ok := util.DictLookup(dictionary, keyMode, "variable_value", s); ok {
			return "'" + translation + "'"
		}
		return value
	}

	return value
}

// patchParameterValue recursively traverses data structures and applies translations to strings
func patchParameterValue(value any, dictionary map[string]string, keyMode string) any {
	switch v := value.(type) {
	case string:
		// Base case: translate string if found in dictionary
		if translation, ok := util.DictLookup(dictionary, keyMode, "plugin_parameter", v); ok {
			return translation
		}
		return v
	case []any:
		// Recursive case: process array elements
		result := make([]any, len(v))
		for i, item := range v {
			result[i] = patchParameterValue(item, dictionary, keyMode)
		}
		return result
	case map[string]any:
		// Recursive case: process object properties
		result := make(map[string]any)
		for key, val := range v {
			result[key] = patchParameterValue(val, dictionary, keyMode)
		}
		return result
	case *util.OrderedMap:
		// Recursive case: process ordered map properties while preserving key order
		result := util.NewOrderedMap()
		for _, key := range v.Keys {
			result.Set(key, patchParameterValue(v.Values[key], dictionary, keyMode))
		}
		return result
	default:
		// Other types (numbers, booleans, null): return as-is
		return v
	}
}

// setupCommandPatchVM creates a Lua VM for custom command patching
func setupCommandPatchVM(script string, dictionary map[string]string, keyMode string) (*lua.LState, error) {
	L := lua.NewState()
	L.SetGlobal("getTranslationByKey", L.NewFunction(makeGetTypedTranslationByKey(dictionary, keyMode)))
	L.SetGlobal("jsonDecode", L.NewFunction(jsonDecode))
	L.SetGlobal("jsonEncode", L.NewFunction(jsonEncode))
	if err := L.DoString(script); err != nil {
		L.Close()
		return nil, err
	}
	return L, nil
}

// makeGetTypedTranslationByKey exposes typed dictionary lookup to project-level
// command patch scripts. The Lua signature is getTranslationByKey(original,
// entryType). Unknown keys are returned unchanged so scripts can safely compare
// the result with the source value.
func makeGetTypedTranslationByKey(dictionary map[string]string, keyMode string) func(*lua.LState) int {
	return func(L *lua.LState) int {
		original := L.ToString(1)
		entryType := L.ToString(2)
		translation, ok := util.DictLookup(dictionary, keyMode, entryType, original)
		if !ok {
			translation = original
		}
		L.Push(lua.LString(translation))
		return 1
	}
}

// applyCommandPatchScript calls the Lua patchCommand function on a single command.
// The Lua function should return (command, changed) where changed is a boolean.
// Only writes back to the command if changed is true, preserving original parameter order.
func applyCommandPatchScript(L *lua.LState, command *rpgmaker.EventCommand) error {
	fn := L.GetGlobal("patchCommand")
	if fn == lua.LNil {
		return nil
	}

	// Build Lua table from command
	cmdTable := L.NewTable()
	cmdTable.RawSetString("code", lua.LNumber(float64(command.Code)))
	cmdTable.RawSetString("indent", lua.LNumber(float64(command.Indent)))

	paramsTable := L.NewTable()
	for i, p := range command.Parameters {
		paramsTable.RawSetInt(i+1, convertToLuaValue(L, p))
	}
	cmdTable.RawSetString("parameters", paramsTable)

	L.Push(fn)
	L.Push(cmdTable)
	if err := L.PCall(1, 2, nil); err != nil {
		return err
	}

	changed := L.ToBool(-1)
	result := L.Get(-2)
	L.Pop(2)

	if !changed {
		return nil
	}

	resultTable, ok := result.(*lua.LTable)
	if !ok {
		return nil
	}

	// Update command from result
	if code := resultTable.RawGetString("code"); code.Type() == lua.LTNumber {
		command.Code = int(code.(lua.LNumber))
	}
	if indent := resultTable.RawGetString("indent"); indent.Type() == lua.LTNumber {
		command.Indent = int(indent.(lua.LNumber))
	}
	if params := resultTable.RawGetString("parameters"); params.Type() == lua.LTTable {
		paramsSlice := convertFromLuaValue(params)
		if arr, ok := paramsSlice.([]interface{}); ok {
			command.Parameters = arr
		}
	}

	return nil
}

// patchCommands patches event commands
func patchCommands(commands []*rpgmaker.EventCommand, patchInfo *domain.PatchInfo) ([]*rpgmaker.EventCommand, error) {
	commandsToDelete := []int{}
	commandIndex := 0
	last101CommandHasSpeakerThumbnail := false

	km := patchInfo.Config.KeyMode
	dict := patchInfo.Dictionary

	// Set up Lua VM for custom command patching if script is provided
	var luaVM *lua.LState
	if patchInfo.Config.CommandPatchScript != "" {
		var err error
		luaVM, err = setupCommandPatchVM(patchInfo.Config.CommandPatchScript, dict, km)
		if err != nil {
			return nil, err
		}
		defer luaVM.Close()
	}

	for commandIndex < len(commands) {
		command := commands[commandIndex]

		// Command 101 is start of dialogue, and if param 4 is a string, it is the speaker name
		if command.Code == 101 {
			if len(command.Parameters) > 4 {
				if key, ok := command.Parameters[4].(string); ok {
					if speakerName, ok := util.DictLookup(dict, km, "speaker", key); ok {
						setHTOriginal(&command.Extras, "parameters[4]", key)
						command.Parameters[4] = speakerName
					}
				}
			}
			last101CommandHasSpeakerThumbnail = false
			if thumbnail, ok := command.Parameters[0].(string); ok {
				if thumbnail != "" {
					last101CommandHasSpeakerThumbnail = true
				}
			}
		}

		// Command 401 is continuation of dialogue and param 0 is the text
		if command.Code == 401 {
			wrapWidth := patchInfo.Config.WrapWidth
			if last101CommandHasSpeakerThumbnail && patchInfo.Config.DynamicWrapWidth {
				wrapWidth -= 15
			}

			dialogueCommands := []*rpgmaker.EventCommand{}
			fullText := ""

			// Collect all consecutive 401 commands
			for commandIndex < len(commands) && commands[commandIndex].Code == 401 {
				dialogueCommands = append(dialogueCommands, commands[commandIndex])
				if len(commands[commandIndex].Parameters) > 0 {
					if text, ok := commands[commandIndex].Parameters[0].(string); ok {
						fullText += text
					}
				}
				commandIndex++
			}
			commandIndex--

			if translation, ok := util.DictLookup(dict, km, "dialogue", fullText); ok {
				setHTOriginal(&dialogueCommands[0].Extras, "parameters[0]", fullText)
				dialogueCommands[0].Parameters[0] = util.Wrap(translation, wrapWidth)
				// Only keep the first command in the dialogue
				for k := (commandIndex - len(dialogueCommands) + 2); k <= commandIndex; k++ {
					commandsToDelete = append(commandsToDelete, k)
				}
			}
		}

		// Command 405 is rolling text and param 0 is the text
		if command.Code == 405 {
			scrollingCommands := []*rpgmaker.EventCommand{}
			fullText := ""

			// Collect all consecutive 405 commands
			for commandIndex < len(commands) && commands[commandIndex].Code == 405 {
				scrollingCommands = append(scrollingCommands, commands[commandIndex])
				if len(commands[commandIndex].Parameters) > 0 {
					if text, ok := commands[commandIndex].Parameters[0].(string); ok {
						fullText += text
					}
				}
				commandIndex++
			}
			commandIndex--

			if translation, ok := util.DictLookup(dict, km, "message", fullText); ok {
				setHTOriginal(&scrollingCommands[0].Extras, "parameters[0]", fullText)
				scrollingCommands[0].Parameters[0] = util.Wrap(translation, patchInfo.Config.WrapWidth)
				// Only keep the first command
				for k := (commandIndex - len(scrollingCommands) + 2); k <= commandIndex; k++ {
					commandsToDelete = append(commandsToDelete, k)
				}
			}
		}

		// Command 102 is display choices and param 0 is an array of string choices
		if command.Code == 102 {
			if choices, ok := command.Parameters[0].([]any); ok {
				for i, choice := range choices {
					if choice, ok := choice.(string); ok {
						if translation, ok := util.DictLookup(dict, km, "choice", choice); ok {
							setHTOriginal(&command.Extras, fmt.Sprintf("parameters[0][%d]", i), choice)
							command.Parameters[0].([]any)[i] = translation
						}
					}
				}
			}
		}

		// Command 108 is comment and param 0 is the text
		if command.Code == 108 {
			if text, ok := command.Parameters[0].(string); ok {
				if translation, ok := util.DictLookup(dict, km, "comment", text); ok {
					setHTOriginal(&command.Extras, "parameters[0]", text)
					command.Parameters[0] = translation
				}
			}
		}

		// Command 408 is choice description and param 0 is the description
		if command.Code == 408 {
			if description, ok := command.Parameters[0].(string); ok {
				if translation, ok := util.DictLookup(dict, km, "comment", description); ok {
					setHTOriginal(&command.Extras, "parameters[0]", description)
					command.Parameters[0] = util.Wrap(util.NoNewline(translation), patchInfo.Config.WrapWidth)
				}
			}
		}

		// Command 303 is name input and param 1 is the length of the input
		if command.Code == 303 {
			length, ok := command.Parameters[1].(float64)
			if ok && length < 10 {
				command.Parameters[1] = 10
			}
		}

		// Command 122 is variable assignment and param 4 is the value
		if command.Code == 122 {
			if len(command.Parameters) > 4 {
				// Check if param 0 is a variable ID that needs patching
				if varID, ok := command.Parameters[0].(float64); ok {
					if slices.Contains(patchInfo.Config.VariablesToPatch, int(varID)) {
						// Check if param 4 is a string value
						if value, ok := command.Parameters[4].(string); ok {
							patchedValue := patchVariableValue(value, dict, km)
							if patchedValue != value {
								setHTOriginal(&command.Extras, "parameters[4]", value)
								command.Parameters[4] = patchedValue
							}
						}
					}
				}
			}
		}

		// Command 355 is Script, 655 is Script continuation
		// Join all lines with \n, translate, put result in 355, delete 655s
		if command.Code == 355 {
			fullScript := ""

			if text, ok := command.Parameters[0].(string); ok {
				fullScript = text
			}

			// Collect consecutive 655 commands, joining with \n
			startOfContinuation := commandIndex + 1
			nextIndex := startOfContinuation
			for nextIndex < len(commands) && commands[nextIndex].Code == 655 {
				if text, ok := commands[nextIndex].Parameters[0].(string); ok {
					fullScript += "\n" + text
				}
				nextIndex++
			}

			// Look up translation
			if translation, ok := util.DictLookup(dict, km, "script", fullScript); ok {
				// Put entire translation in 355 command
				setHTOriginal(&command.Extras, "parameters[0]", fullScript)
				command.Parameters[0] = translation

				// Mark all 655 commands for deletion
				for i := startOfContinuation; i < nextIndex; i++ {
					commandsToDelete = append(commandsToDelete, i)
				}
			}

			// Do not skip continuation commands here. Project-level command patch
			// scripts must receive each code 655 command because some plugins use
			// unquoted continuation lines as their display-text arguments.
		}

		// Command 357 is a plugin call, param 0 is the plugin name, param 1 is the function name, param 3 is the options
		if command.Code == 357 {
			if len(command.Parameters) > 3 {
				if plugin, ok := command.Parameters[0].(string); ok {
					if function, ok := command.Parameters[1].(string); ok {
						for _, parameter := range patchInfo.Config.ParametersToPatch {
							if parameter.Plugin == plugin && parameter.Function == function {
								switch parameter.RootType {
								case "string":
									if options, ok := command.Parameters[3].(string); ok {
										if translation, ok := util.DictLookup(dict, km, "plugin_parameter", options); ok {
											setHTOriginal(&command.Extras, "parameters[3]", options)
											command.Parameters[3] = util.Wrap(translation, patchInfo.Config.WrapWidth)
										}
									}
								case "array":
									if options, ok := command.Parameters[3].([]any); ok {
										patchedOptions := patchParameterValue(options, dict, km)
										if originalValueString(patchedOptions) != originalValueString(options) {
											setHTOriginal(&command.Extras, "parameters[3]", originalValueString(options))
											command.Parameters[3] = patchedOptions
										}
									}
								case "object":
									options := command.Parameters[3]
									patchedOptions := patchParameterValue(options, dict, km)
									if originalValueString(patchedOptions) != originalValueString(options) {
										setHTOriginal(&command.Extras, "parameters[3]", originalValueString(options))
										command.Parameters[3] = patchedOptions
									}
								}
							}
						}
					}
				}
			}
		}

		// Apply custom command patch script if configured
		if luaVM != nil {
			if err := applyCommandPatchScript(luaVM, command); err != nil {
				return nil, err
			}
		}

		commandIndex++
	}

	// Filter out commands marked for deletion
	newCommands := commands[:0]
	for idx, command := range commands {
		if slices.Contains(commandsToDelete, idx) {
			continue
		}
		newCommands = append(newCommands, command)
	}

	return newCommands, nil
}
