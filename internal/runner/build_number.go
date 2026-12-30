package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// monotonicBuildNumber keeps requested when it is above every build App Store
// Connect already holds for this marketing version, and otherwise returns the
// next free number. The requested number counts commits, so an application that
// was uploaded by another builder can already be ahead of it, and Apple refuses
// a build number that does not increase.
func monotonicBuildNumber(ctx context.Context, api *appStoreConnectClient, bundleID, marketingVersion, requested string) (string, error) {
	leading, err := strconv.ParseUint(strings.SplitN(requested, ".", 2)[0], 10, 64)
	if err != nil || !buildPattern.MatchString(requested) {
		return "", fmt.Errorf("invalid TestFlight build number")
	}
	highest, err := highestASCBuildNumber(ctx, api, bundleID, marketingVersion)
	if err != nil {
		return "", err
	}
	if leading > highest {
		return requested, nil
	}
	next := strconv.FormatUint(highest+1, 10)
	if highest == ^uint64(0) || !buildPattern.MatchString(next) {
		return "", fmt.Errorf("cannot increment App Store Connect build number")
	}
	return next, nil
}

func findASCApp(ctx context.Context, api *appStoreConnectClient, bundleID string) (string, error) {
	query := url.Values{"filter[bundleId]": {bundleID}, "limit": {"200"}}
	var response ascListResponse
	if err := api.request(ctx, http.MethodGet, "/v1/apps", query, nil, &response); err != nil {
		return "", err
	}
	for _, app := range response.Data {
		var attributes struct {
			BundleID string `json:"bundleId"`
		}
		if json.Unmarshal(app.Attributes, &attributes) == nil && attributes.BundleID == bundleID {
			return app.ID, nil
		}
	}
	return "", fmt.Errorf("no exact App Store Connect app exists for the uploaded bundle identifier")
}

// highestASCBuildNumber returns the largest leading build-number component App
// Store Connect holds for one marketing version, or 0 when it holds none.
func highestASCBuildNumber(ctx context.Context, api *appStoreConnectClient, bundleID, marketingVersion string) (uint64, error) {
	if api == nil || !bundleIDPattern.MatchString(bundleID) || marketingVersion == "" {
		return 0, fmt.Errorf("invalid TestFlight build numbering metadata")
	}
	appID, err := findASCApp(ctx, api, bundleID)
	if err != nil {
		return 0, err
	}
	apiPath := "/v1/builds"
	query := url.Values{
		"filter[app]":                       {appID},
		"filter[preReleaseVersion.version]": {marketingVersion},
		"limit":                             {"200"},
	}
	var highest uint64
	for page := 0; page < 100; page++ {
		var response ascListResponse
		if err := api.request(ctx, http.MethodGet, apiPath, query, nil, &response); err != nil {
			return 0, err
		}
		for _, resource := range response.Data {
			var attributes struct {
				Version string `json:"version"`
			}
			if err := json.Unmarshal(resource.Attributes, &attributes); err != nil {
				return 0, fmt.Errorf("parse App Store Connect build number")
			}
			first := strings.SplitN(attributes.Version, ".", 2)[0]
			value, err := strconv.ParseUint(first, 10, 64)
			if err == nil && value > highest {
				highest = value
			}
		}
		if response.Links.Next == "" {
			return highest, nil
		}
		apiPath, query, err = validatedASCNextPage(api.baseURL, response.Links.Next)
		if err != nil {
			return 0, err
		}
	}
	return 0, fmt.Errorf("too many App Store Connect build pages")
}

func validatedASCNextPage(baseURL, next string) (string, url.Values, error) {
	base, baseErr := url.Parse(baseURL)
	page, pageErr := url.Parse(next)
	if baseErr != nil || pageErr != nil || page.Scheme != base.Scheme || page.Host != base.Host || page.User != nil ||
		page.Fragment != "" || page.Path != "/v1/builds" {
		return "", nil, fmt.Errorf("invalid App Store Connect pagination link")
	}
	return page.Path, page.Query(), nil
}
