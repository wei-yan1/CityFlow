package handler

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"cityflow/app/gateway/cmd/api/internal/svc"
	taskclient "cityflow/app/task/cmd/rpc/taskclient"
	"cityflow/internal/platform/httpkit"
)

// The public inbox contract is unchanged in shape (list / unread / mark read),
// but paging is keyset based: cursor + limit replace offset. The messages
// themselves live in Task's inbox module; Gateway only forwards the caller's
// own mailbox.

type notificationListBody struct {
	UnreadOnly bool   `json:"unread_only"`
	Cursor     string `json:"cursor"`
	Limit      int    `json:"limit"`
}

func ListNotifications(s *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := requestUser(r); !ok {
			httpkit.WriteError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		query := r.URL.Query()
		body := notificationListBody{
			UnreadOnly: strings.EqualFold(query.Get("unread"), "true"),
			Cursor:     strings.TrimSpace(query.Get("cursor")),
			Limit:      20,
		}
		if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
			limit, err := strconv.Atoi(raw)
			if err != nil || limit <= 0 {
				httpkit.WriteError(w, http.StatusBadRequest, "limit must be a positive integer")
				return
			}
			body.Limit = limit
		}
		payload, err := json.Marshal(body)
		if err != nil {
			httpkit.WriteError(w, http.StatusInternalServerError, "could not encode request")
			return
		}
		reply, err := s.Task.ListNotifications(rpcContext(r), &taskclient.JsonBody{BodyJson: payload})
		if err != nil {
			writeNotificationError(w, err)
			return
		}
		writeRawJSON(w, http.StatusOK, reply.GetBodyJson())
	}
}

func UnreadNotifications(s *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := requestUser(r); !ok {
			httpkit.WriteError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		reply, err := s.Task.UnreadNotifications(rpcContext(r), &taskclient.Empty{})
		if err != nil {
			writeNotificationError(w, err)
			return
		}
		writeRawJSON(w, http.StatusOK, reply.GetBodyJson())
	}
}

func MarkNotificationsRead(s *svc.ServiceContext) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := requestUser(r); !ok {
			httpkit.WriteError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		var body struct {
			IDs []string `json:"ids"`
			All bool     `json:"all"`
		}
		raw, err := readBody(w, r)
		if err != nil {
			httpkit.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				httpkit.WriteError(w, http.StatusBadRequest, "invalid notification payload")
				return
			}
		}
		payload, err := json.Marshal(body)
		if err != nil {
			httpkit.WriteError(w, http.StatusInternalServerError, "could not encode request")
			return
		}
		reply, err := s.Task.MarkNotificationsRead(rpcContext(r), &taskclient.JsonBody{BodyJson: payload})
		if err != nil {
			writeNotificationError(w, err)
			return
		}
		writeRawJSON(w, http.StatusOK, reply.GetBodyJson())
	}
}

func writeNotificationError(w http.ResponseWriter, err error) {
	httpkit.WriteGRPCError(w, err, httpkit.GRPCErrorMessages{
		Unauthenticated: "authentication required",
		Forbidden:       "operation is not allowed",
		NotFound:        "notification not found",
		BadRequest:      "invalid notification request",
		Unavailable:     "notifications are temporarily unavailable",
		Internal:        "could not process notification request",
	})
}
