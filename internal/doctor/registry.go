package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Login is the credential configured for a registry.
type Login struct {
	Name     string // the registry's name in "ctl registry list"
	URL      string // "https://ghcr.io"
	Username string
	Password string
}

// hasCreds says whether the login carries a credential; a Login without one
// only records how the registry is reached (plain HTTP).
func (l *Login) hasCreds() bool { return l != nil && l.Username != "" }

// ImageRef is an image reference split into what a registry request needs.
type ImageRef struct {
	Registry string // host[:port], "registry-1.docker.io" for Docker Hub
	Repo     string // "org/name", "library/nginx" for official images
	Tag      string // tag or digest
	Display  string // the reference as written
}

// ParseImage splits ref the way the container runtime does: the first path
// element is a registry only if it looks like a host.
func ParseImage(ref string) (ImageRef, error) {
	display := ref
	if ref == "" || strings.ContainsAny(ref, " \t") || strings.HasPrefix(ref, "-") {
		return ImageRef{}, fmt.Errorf("%q is not an image reference", ref)
	}
	tag := "latest"
	if i := strings.Index(ref, "@"); i >= 0 {
		ref, tag = ref[:i], ref[i+1:]
	} else if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref, tag = ref[:i], ref[i+1:]
	}
	host, repo := "", ref
	if first, rest, ok := strings.Cut(ref, "/"); ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		host, repo = first, rest
	}
	if host == "" || host == "docker.io" || host == "index.docker.io" {
		host = "registry-1.docker.io"
		if !strings.Contains(repo, "/") {
			repo = "library/" + repo
		}
	}
	if repo == "" {
		return ImageRef{}, fmt.Errorf("%q has no repository", display)
	}
	return ImageRef{Registry: host, Repo: repo, Tag: tag, Display: display}, nil
}

// CheckPull asks the registry, with login when there is one, whether the
// manifest of ref can be read, which is what a pull needs first. It sends the
// credential only to the registry itself and to the token service that
// registry names.
func CheckPull(ctx context.Context, hc *http.Client, ref ImageRef, login *Login) Check {
	c := Check{ID: "registry", Category: "registry", Subject: ref.Display, Scope: Cluster}
	base := "https://" + ref.Registry
	if login != nil && strings.HasPrefix(login.URL, "http://") {
		base = strings.TrimSuffix(login.URL, "/")
	}
	manifest := fmt.Sprintf("%s/v2/%s/manifests/%s", base, ref.Repo, ref.Tag)

	resp, err := doRequest(ctx, hc, http.MethodHead, manifest, nil, nil)
	if err != nil {
		c.Status = Fail
		c.Scope = External
		c.Message = fmt.Sprintf("cannot reach %s from the leader: %v", ref.Registry, err)
		c.Next = []string{"check this node's DNS and outbound access to " + ref.Registry, "if the registry uses plain HTTP, add it with: ctl registry add --url http://" + ref.Registry + " ..."}
		return c
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		c.Status = Pass
		c.Message = "a pull works anonymously"
		if login.hasCreds() {
			c.Message = "the manifest is readable (login " + login.Name + " is configured)"
		}
		return c
	case http.StatusUnauthorized:
	case http.StatusNotFound:
		c.Status = Fail
		c.Message = fmt.Sprintf("%s has no %s:%s (or it is private and the registry hides it from this login)", ref.Registry, ref.Repo, ref.Tag)
		c.Next = notFoundNext(ref, login)
		return c
	default:
		c.Status = Fail
		c.Message = fmt.Sprintf("%s answered %s", ref.Registry, resp.Status)
		return c
	}

	// 401: follow the Www-Authenticate challenge.
	token, authErr := fetchToken(ctx, hc, resp.Header.Get("Www-Authenticate"), ref, login)
	if authErr != nil {
		return denied(c, ref, login, authErr)
	}
	var hdr http.Header
	if token != "" {
		hdr = http.Header{"Authorization": {"Bearer " + token}}
	} else if login.hasCreds() {
		hdr = http.Header{"Authorization": {basic(login)}}
	}
	again, err := doRequest(ctx, hc, http.MethodHead, manifest, hdr, nil)
	if err != nil {
		c.Status, c.Scope = Fail, External
		c.Message = fmt.Sprintf("cannot reach %s: %v", ref.Registry, err)
		return c
	}
	defer again.Body.Close()
	switch again.StatusCode {
	case http.StatusOK:
		c.Status = Pass
		if login.hasCreds() {
			c.Message = "pull works with login " + login.Name
		} else {
			c.Message = "pull works anonymously"
		}
	case http.StatusNotFound:
		c.Status = Fail
		c.Message = fmt.Sprintf("%s:%s does not exist on %s", ref.Repo, ref.Tag, ref.Registry)
		if login.hasCreds() {
			c.Message = fmt.Sprintf("signed in as %s, but %s:%s does not exist", login.Username, ref.Repo, ref.Tag)
		}
		c.Next = []string{"check the image name and tag"}
	default:
		return denied(c, ref, login, fmt.Errorf("%s", again.Status))
	}
	return c
}

func notFoundNext(ref ImageRef, login *Login) []string {
	if !login.hasCreds() {
		return []string{"check the name and tag; if the image is private, add a login: ctl registry add --name NAME --url https://" + ref.Registry + " --username USER --password-file FILE"}
	}
	return []string{"check the name and tag; login " + login.Name + " may lack access to this repository"}
}

func denied(c Check, ref ImageRef, login *Login, cause error) Check {
	c.Status = Fail
	if !login.hasCreds() {
		c.Message = fmt.Sprintf("%s requires a login and none is configured for it (%v)", ref.Registry, cause)
		c.Next = []string{"ctl registry add --name NAME --url https://" + ref.Registry + " --username USER --password-file FILE"}
		return c
	}
	c.Message = fmt.Sprintf("login %s was refused by %s or lacks access to %s (%v)", login.Name, ref.Registry, ref.Repo, cause)
	c.Next = []string{"ctl registry update " + login.Name + " --password-file FILE   (a token may have expired or lack the read:packages scope)"}
	return c
}

func basic(l *Login) string {
	req, _ := http.NewRequest(http.MethodGet, "http://x", nil)
	req.SetBasicAuth(l.Username, l.Password)
	return req.Header.Get("Authorization")
}

// fetchToken answers a Bearer challenge. A Basic challenge needs no token.
func fetchToken(ctx context.Context, hc *http.Client, challenge string, ref ImageRef, login *Login) (string, error) {
	scheme, params := parseChallenge(challenge)
	if !strings.EqualFold(scheme, "bearer") {
		return "", nil
	}
	realm := params["realm"]
	u, err := url.Parse(realm)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", errors.New("the registry named an unusable token service")
	}
	q := u.Query()
	if s := params["service"]; s != "" {
		q.Set("service", s)
	}
	q.Set("scope", "repository:"+ref.Repo+":pull")
	u.RawQuery = q.Encode()
	var hdr http.Header
	if login.hasCreds() {
		hdr = http.Header{"Authorization": {basic(login)}}
	}
	resp, err := doRequest(ctx, hc, http.MethodGet, u.String(), hdr, nil)
	if err != nil {
		return "", fmt.Errorf("token service: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token service answered %s", resp.Status)
	}
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(&body); err != nil {
		return "", fmt.Errorf("token service reply: %w", err)
	}
	if body.Token != "" {
		return body.Token, nil
	}
	return body.AccessToken, nil
}

// parseChallenge reads `Bearer realm="...",service="..."`.
func parseChallenge(h string) (string, map[string]string) {
	scheme, rest, _ := strings.Cut(strings.TrimSpace(h), " ")
	params := map[string]string{}
	for _, part := range strings.Split(rest, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok {
			params[strings.ToLower(k)] = strings.Trim(v, `"`)
		}
	}
	return scheme, params
}

func doRequest(ctx context.Context, hc *http.Client, method, u string, hdr http.Header, _ []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json")
	for k, v := range hdr {
		req.Header[k] = v
	}
	return hc.Do(req)
}
