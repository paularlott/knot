package web

import (
	"net/http"
	"net/url"

	"github.com/paularlott/knot/internal/log"
	"github.com/paularlott/knot/internal/oauth2"
)

func HandleOAuth2GrantPage(w http.ResponseWriter, r *http.Request) {
	denyFraming(w)
	tmpl, err := newTemplate("oauth2_grant.tmpl")
	if err != nil {
		log.Error(err.Error())
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	_, data := getCommonTemplateData(r)

	// Get OAuth2 parameters from query
	data["clientId"] = r.URL.Query().Get("client_id")
	data["redirectURI"] = r.URL.Query().Get("redirect_uri")
	data["scope"] = r.URL.Query().Get("scope")
	data["state"] = r.URL.Query().Get("state")
	data["codeChallenge"] = r.URL.Query().Get("code_challenge")
	data["codeChallengeMethod"] = r.URL.Query().Get("code_challenge_method")
	// The resource indicator (RFC 8707) is carried through the approval so
	// the code is bound to it; HandleGrant validates it again.
	data["resource"] = r.URL.Query().Get("resource")

	clientName, err := oauth2.ValidateClient(r.URL.Query().Get("client_id"), r.URL.Query().Get("redirect_uri"))
	if err != nil {
		http.Error(w, "invalid_request: "+err.Error(), http.StatusBadRequest)
		return
	}
	data["clientName"] = clientName

	if u, err := url.Parse(r.URL.Query().Get("redirect_uri")); err == nil {
		data["redirectDomain"] = u.Hostname()
	}

	err = tmpl.Execute(w, data)
	if err != nil {
		log.Error(err.Error())
	}
}
