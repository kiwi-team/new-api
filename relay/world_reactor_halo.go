package relay

import (
	"context"
	"time"

	"github.com/QuantumNous/new-api/pkg/reactorwire"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"google.golang.org/protobuf/types/known/emptypb"
)

// The model holds each axis until changed. Opposite keys cancel.
type haloAxes struct {
	forward, right, yaw, pitch int
}

func haloMovement(keys []string) (a haloAxes) {
	for _, key := range keys {
		switch key {
		case "w":
			a.forward++
		case "s":
			a.forward--
		case "d":
			a.right++
		case "a":
			a.right--
		case "arrowright":
			a.yaw++
		case "arrowleft":
			a.yaw--
		case "arrowup":
			a.pitch++
		case "arrowdown":
			a.pitch--
		}
	}
	return a
}

// A command may succeed with an empty response. Notifications are independent
// of request IDs, including an asynchronous start_failed after start succeeds.
type haloCommand struct {
	name    string
	args    map[string]any
	uploads map[string]*reactorwire.FileRef
}

func haloRefusal(code string) string {
	switch code {
	case "locked_while_running", "already_running", "missing_first_frame", "missing_prompt",
		"unsupported_media", "undecodable_image", "too_many_references", "reference_too_elongated",
		"unsupported_value", "action_too_long", "prompt_too_long", "not_ready", "invalid_command":
		return code
	default:
		return "upstream_rejected"
	}
}

func (r *reactorWorld) runHalo(setup context.Context, world *dto.WorldCreate) {
	var setupCommands []haloCommand
	var items []any
	images := append([]dto.WorldImage{*world.ReferenceImage}, world.CharacterImages...)
	for i := range images {
		ref, detail := r.coordinator.upload(setup, &images[i])
		if detail != "" {
			select {
			case <-r.stop:
				// No setup command has been sent yet. The owner releases the GPU.
				r.emit(worldProviderEvent{Type: "ended", Reason: "reset"})
			default:
				r.emit(worldProviderEvent{Type: "rejected", ErrorCode: "image_upload_failed", ErrorDetail: detail})
			}
			return
		}
		_ = r.notify(&reactorwire.Control{FileUploaded: ref})
		if i == 0 {
			setupCommands = append(setupCommands, haloCommand{name: "set_first_frame", uploads: map[string]*reactorwire.FileRef{"image": ref}})
		} else {
			// The SDK keeps nested FileRefs in data.items, in caller order.
			items = append(items, map[string]any{"upload_id": ref.UploadId, "name": ref.Name, "mime_type": ref.MimeType, "size": ref.Size})
		}
	}
	if len(items) > 0 {
		setupCommands = append(setupCommands, haloCommand{name: "set_references", args: map[string]any{"items": items}})
	}
	setupCommands = append(setupCommands, haloCommand{name: "set_prompt", args: map[string]any{"prompt": *world.Prompt}})
	if world.Seed != nil {
		setupCommands = append(setupCommands, haloCommand{name: "set_seed", args: map[string]any{"seed": *world.Seed}})
	}
	setupCommands = append(setupCommands, haloCommand{name: "start"})

	var initID, resetID, clientEventID string
	var axes, requested haloAxes
	pending := make(map[string]string) // One client event, at most two axis commands.
	setupDone := setup.Done()
	var stopDeadline <-chan time.Time
	stop := r.stop
	beat := time.NewTicker(3 * time.Second)
	defer beat.Stop()
	var lastState string
	for {
		if stop != nil && setup.Err() == nil && initID == "" && len(setupCommands) > 0 {
			cmd := setupCommands[0]
			var err error
			initID, err = r.command(cmd.name, cmd.args, cmd.uploads)
			if err != nil {
				return
			}
			setupCommands = setupCommands[1:]
		}
		var controls <-chan dto.WorldCommand
		if stop != nil && len(setupCommands) == 0 && initID == "" && len(pending) == 0 {
			controls = r.commands
		}
		select {
		case <-r.ctx.Done():
			return
		case <-r.lost:
			return
		case <-stopDeadline:
			return
		case <-setupDone:
			if setup.Err() == context.DeadlineExceeded {
				r.emit(worldProviderEvent{Type: "rejected", ErrorCode: "session_ready_timeout"})
				return
			}
			// Stopping cancels HTTP setup. The stop case below sends reset on the
			// already-connected data channel even while start is awaiting a reply.
			setupDone = nil
		case <-beat.C:
			if r.notify(&reactorwire.Control{Ping: &emptypb.Empty{}}) != nil {
				return
			}
		case <-stop:
			stop = nil
			setupDone = nil
			stopDeadline = time.After(6 * time.Second)
			var err error
			resetID, err = r.command("reset", nil, nil)
			if err != nil {
				return
			}
		case cmd := <-controls:
			var commands []haloCommand
			clientEventID = cmd.EventID
			switch cmd.Type {
			case "world.control":
				requested = haloMovement(cmd.Keys)
				if requested.forward != axes.forward || requested.right != axes.right {
					commands = append(commands, haloCommand{name: "set_move", args: map[string]any{"forward": requested.forward, "right": requested.right}})
				}
				if requested.yaw != axes.yaw || requested.pitch != axes.pitch {
					commands = append(commands, haloCommand{name: "set_look", args: map[string]any{"yaw": requested.yaw, "pitch": requested.pitch}})
				}
			case "world.action":
				args := map[string]any{"name": cmd.Name}
				if cmd.Name == "custom" {
					args["text"] = *cmd.Text
				}
				commands = append(commands, haloCommand{name: "set_action", args: args})
			case "world.pause":
				commands = append(commands, haloCommand{name: "set_paused", args: map[string]any{"paused": *cmd.Paused}})
			case "world.instruct":
				commands = append(commands, haloCommand{name: "set_prompt", args: map[string]any{"prompt": *cmd.Text}})
			}
			for _, c := range commands {
				id, err := r.command(c.name, c.args, nil)
				if err != nil {
					return
				}
				pending[id] = c.name
			}
		case reply := <-r.responses:
			if reply.Kind == reactorwire.Kind_RESPONSE && reply.RequestId != "" {
				switch reply.RequestId {
				case resetID:
					if reply.Error == nil {
						r.emit(worldProviderEvent{Type: "ended", Reason: "reset"})
					}
					return
				case initID:
					if reply.Error != nil {
						r.emit(worldProviderEvent{Type: "rejected", ErrorCode: haloRefusal(reply.Error.Code)})
						return
					}
					initID = ""
					if len(setupCommands) == 0 && stop != nil {
						setupDone = nil
					}
				default:
					if name, ok := pending[reply.RequestId]; ok {
						delete(pending, reply.RequestId)
						if reply.Error != nil {
							r.emit(worldProviderEvent{Type: "control_error", EventID: clientEventID, ErrorCode: haloRefusal(reply.Error.Code)})
						} else if name == "set_move" {
							axes.forward, axes.right = requested.forward, requested.right
						} else if name == "set_look" {
							axes.yaw, axes.pitch = requested.yaw, requested.pitch
						}
					}
				}
			}
			msg := reply.GetMessage()
			switch msg.GetType() {
			case "state_update":
				state := msg.Data.AsMap()
				if problem, ok := state["error"].(map[string]any); ok && problem["code"] == "start_failed" {
					r.emit(worldProviderEvent{Type: "rejected", ErrorCode: "start_failed"})
					return
				}
				phase, _ := state["state"].(string)
				if phase == lastState {
					continue
				}
				previous := lastState
				lastState = phase
				switch phase {
				case "running":
					r.live.Store(true)
					if previous == "paused" {
						r.emit(worldProviderEvent{Type: "live"})
					}
				case "paused":
					r.live.Store(false)
					r.emit(worldProviderEvent{Type: "paused"})
				}
			case "generation_started":
				if lastState != "paused" {
					r.live.Store(true)
				}
			case "chunk_complete":
				chunk := make(map[string]any)
				for _, field := range []string{"index", "frames", "frames_total", "action", "action_text", "scene", "scene_live"} {
					if v := msg.GetData().GetFields()[field]; v != nil {
						chunk[field] = v.AsInterface()
					}
				}
				r.emit(worldProviderEvent{Type: "chunk_complete", Chunk: chunk})
			case "generation_complete":
				event := worldProviderEvent{Type: "ended"}
				switch reason, _ := msg.Data.AsMap()["reason"].(string); reason {
				case "reset", "client_ended":
					event.Reason = reason
				default:
					event.Reason, event.Failed = "upstream_interrupted", true
				}
				r.emit(event)
				return
			}
		}
	}
}
