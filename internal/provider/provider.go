package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	internalclient "terraform-provider-plural/internal/client"
	"terraform-provider-plural/internal/common"
	ds "terraform-provider-plural/internal/datasource"
	r "terraform-provider-plural/internal/resource"

	"github.com/hashicorp/terraform-plugin-framework-validators/boolvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/pluralsh/console/go/client"
	"github.com/pluralsh/plural-cli/pkg/console"
	"github.com/samber/lo"
)

var _ provider.Provider = &PluralProvider{}

// PluralProvider defines the Plural provider implementation.
type PluralProvider struct {
	version string
}

// pluralProviderModel describes the Plural provider data model.
type pluralProviderModel struct {
	ConsoleUrl  types.String       `tfsdk:"console_url"`
	AccessToken types.String       `tfsdk:"access_token"`
	UseCli      types.Bool         `tfsdk:"use_cli"`
	Kubeconfig  *common.Kubeconfig `tfsdk:"kubeconfig"`
	OIDC        *oidcModel         `tfsdk:"oidc"`
}

// oidcModel configures exchanging an external OIDC token (i.e. from a CI system or cloud workload identity)
// for a Plural Console access token.
type oidcModel struct {
	TokenFile  types.String `tfsdk:"token_file"`
	ActorEmail types.String `tfsdk:"actor_email"`
}

type authedTransport struct {
	scheme  string
	token   string
	wrapped http.RoundTripper
}

const oidcExchangeTimeout = 30 * time.Second

// exchangeOIDCToken trades an OIDC JWT for a Plural Console access token via the console's /v1/token/exchange endpoint.
func exchangeOIDCToken(ctx context.Context, consoleUrl, jwt, email string) (string, error) {
	body, err := json.Marshal(map[string]string{"jwt": jwt, "email": email})
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(consoleUrl, "/")+"/v1/token/exchange", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	res, err := (&http.Client{Timeout: oidcExchangeTimeout}).Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()

	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return "", err
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token exchange failed with status %d: %s", res.StatusCode, strings.TrimSpace(string(raw)))
	}

	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("could not parse token exchange response: %w", err)
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("token exchange response did not contain an access token")
	}
	return out.AccessToken, nil
}

func (t *authedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	scheme := t.scheme
	if scheme == "" {
		scheme = "Token"
	}
	req.Header.Set("Authorization", scheme+" "+t.token)
	return t.wrapped.RoundTrip(req)
}

func (p *PluralProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "plural"
	resp.Version = p.version
}

func (p *PluralProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Attributes: map[string]schema.Attribute{
			"console_url": schema.StringAttribute{
				MarkdownDescription: "Plural Console URL, i.e. `https://console.demo.onplural.sh`. Can be sourced from `PLURAL_CONSOLE_URL`.",
				Optional:            true,
				Validators: []validator.String{
					stringvalidator.ConflictsWith(path.MatchRoot("use_cli")),
				},
			},
			"access_token": schema.StringAttribute{
				MarkdownDescription: "Plural Console access token. Can be sourced from `PLURAL_ACCESS_TOKEN`.",
				Optional:            true,
				Sensitive:           true,
				Validators: []validator.String{
					stringvalidator.AlsoRequires(path.MatchRoot("console_url")),
					stringvalidator.ConflictsWith(path.MatchRoot("use_cli"), path.MatchRoot("oidc")),
				},
			},
			"use_cli": schema.BoolAttribute{
				MarkdownDescription: "Use Plural CLI `plural cd login` command for authentication. Can be sourced from `PLURAL_USE_CLI`.",
				Optional:            true,
				Validators: []validator.Bool{
					boolvalidator.ConflictsWith(
						path.MatchRoot("console_url"),
						path.MatchRoot("access_token"),
						path.MatchRoot("oidc"),
					),
				},
			},
			"oidc": schema.SingleNestedAttribute{
				MarkdownDescription: "Exchange an external OIDC token (i.e. a CI/CD or cloud workload identity JWT) for a Plural Console access token. " +
					"Requires a federated credential configured in Plural Console for the token's issuer.",
				Optional: true,
				Attributes: map[string]schema.Attribute{
					"token_file": schema.StringAttribute{
						MarkdownDescription: "Path to a file containing the OIDC token to exchange. Can be sourced from `PLURAL_OIDC_TOKEN_FILE`.",
						Optional:            true,
					},
					"actor_email": schema.StringAttribute{
						MarkdownDescription: "Email of the Plural user to exchange the token for. Can be sourced from `PLURAL_OIDC_ACTOR_EMAIL`.",
						Optional:            true,
					},
				},
			},
			"kubeconfig": common.KubeconfigProviderSchema(),
		},
	}
}

func (p *PluralProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	consoleUrl := os.Getenv("PLURAL_CONSOLE_URL")
	accessToken := os.Getenv("PLURAL_ACCESS_TOKEN")
	useCli, _ := strconv.ParseBool(os.Getenv("PLURAL_USE_CLI"))

	oidcTokenFile := os.Getenv("PLURAL_OIDC_TOKEN_FILE")
	oidcActorEmail := os.Getenv("PLURAL_OIDC_ACTOR_EMAIL")

	var data pluralProviderModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if data.OIDC != nil {
		if !data.OIDC.TokenFile.IsNull() {
			oidcTokenFile = data.OIDC.TokenFile.ValueString()
		}
		if !data.OIDC.ActorEmail.IsNull() {
			oidcActorEmail = data.OIDC.ActorEmail.ValueString()
		}
	}
	// the oidc block (or its env vars) is only used when no other credentials were explicitly provided
	authScheme := "Token"

	if !data.ConsoleUrl.IsNull() {
		consoleUrl = data.ConsoleUrl.ValueString()
	}

	if !data.AccessToken.IsNull() {
		accessToken = data.AccessToken.ValueString()
	}

	if !data.UseCli.IsNull() {
		useCli = data.UseCli.ValueBool()
	}

	// An explicit oidc block always selects OIDC. Env-sourced OIDC settings are only used as a fallback
	// when neither the CLI nor an access token has been selected.
	useOIDC := data.OIDC != nil || (!useCli && accessToken == "" && oidcTokenFile != "")

	if useOIDC {
		if consoleUrl == "" {
			resp.Diagnostics.AddAttributeError(path.Root("console_url"), "Missing Plural Console URL",
				"A Plural Console URL is required for OIDC token exchange. Set `console_url` or the PLURAL_CONSOLE_URL environment variable.")
		}
		if oidcTokenFile == "" {
			resp.Diagnostics.AddAttributeError(path.Root("oidc").AtName("token_file"), "Missing OIDC Token File",
				"Set `oidc.token_file` or the PLURAL_OIDC_TOKEN_FILE environment variable.")
		}
		if oidcActorEmail == "" {
			resp.Diagnostics.AddAttributeError(path.Root("oidc").AtName("actor_email"), "Missing OIDC Actor Email",
				"Set `oidc.actor_email` or the PLURAL_OIDC_ACTOR_EMAIL environment variable.")
		}

		if !resp.Diagnostics.HasError() {
			raw, err := os.ReadFile(oidcTokenFile)
			if err != nil {
				resp.Diagnostics.AddAttributeError(path.Root("oidc").AtName("token_file"), "Cannot Read OIDC Token File", err.Error())
			} else {
				accessToken, err = exchangeOIDCToken(ctx, consoleUrl, strings.TrimSpace(string(raw)), oidcActorEmail)
				if err != nil {
					resp.Diagnostics.AddError("OIDC Token Exchange Failed", err.Error())
				}
				authScheme = "Bearer"
			}
		}
	} else if useCli {
		config := console.ReadConfig()
		accessToken = config.Token
		consoleUrl = config.Url

		if consoleUrl == "" {
			resp.Diagnostics.AddAttributeError(
				path.Root("use_cli"),
				"Missing Plural Console URL",
				"The provider could not read Plural Console URL from Plural CLI. "+
					"Run `plural cd login` to save your credentials first. "+
					"You can also specify Plural Console URL and access token directly, see documentation for more information.",
			)
		}

		if accessToken == "" {
			resp.Diagnostics.AddAttributeError(
				path.Root("use_cli"),
				"Missing Plural Access Token",
				"The provider could not read Plural Console access token from Plural CLI. "+
					"Run `plural cd login` to save your credentials first. "+
					"You can also specify Plural Console URL and access token directly, see documentation for more information.",
			)
		}
	} else {
		if consoleUrl == "" {
			resp.Diagnostics.AddAttributeError(
				path.Root("console_url"),
				"Missing Plural Console URL",
				"The provider cannot create the Plural Console client as there is a missing or empty value for the Plural Console URL. "+
					"Set the URL value in the configuration or use the PLURAL_CONSOLE_URL environment variable. "+
					"If either is already set, ensure the value is not empty. "+
					"You can also use Plural CLI for authentication, see documentation for more information.",
			)
		}

		if accessToken == "" {
			resp.Diagnostics.AddAttributeError(
				path.Root("access_token"),
				"Missing Plural Console Access Token",
				"The provider cannot create the Plural Console client as there is a missing or empty value for the Plural Console access token. "+
					"Set the URL value in the configuration or use the PLURAL_ACCESS_TOKEN environment variable. "+
					"If either is already set, ensure the value is not empty. "+
					"You can also use Plural CLI for authentication, see documentation for more information.",
			)
		}
	}

	data.Kubeconfig.FromEnvVars()
	var kubeClient *common.KubeClient
	var err error
	if data.Kubeconfig != nil {
		kubeClient, err = common.NewKubeClient(ctx, data.Kubeconfig, lo.ToPtr(console.OperatorNamespace))
		if err != nil {
			resp.Diagnostics.AddError("Cannot Create Kubernetes Client", err.Error())
		}
	}

	if resp.Diagnostics.HasError() {
		return
	}

	httpClient := http.Client{
		Transport: &authedTransport{
			scheme:  authScheme,
			token:   accessToken,
			wrapped: http.DefaultTransport,
		},
	}

	consoleClient := client.NewClient(&httpClient, fmt.Sprintf("%s/gql", consoleUrl), nil)
	internalClient := internalclient.NewClient(consoleClient)

	resp.ResourceData = common.NewProviderData(internalClient, consoleUrl, kubeClient)
	resp.DataSourceData = common.NewProviderData(internalClient, consoleUrl, kubeClient)
}

func (p *PluralProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		r.NewProjectResource,
		r.NewClusterResource,
		r.NewGitRepositoryResource,
		r.NewServiceDeploymentResource,
		r.NewServiceContextResource,
		r.NewInfrastructureStackResource,
		r.NewCustomStackRunResource,
		r.NewRbacResource,
		r.NewPolicyResource,
		r.NewBindingPolicyResource,
		r.NewGlobalServiceResource,
		r.NewGroupMemberResource,
		r.NewGroupResource,
		r.NewUserResource,
		r.NewPrAutomationTriggerResource,
		r.NewStackRunTriggerResource,
		r.NewSharedSecretResource,
		r.NewOIDCProviderResourceResource,
		r.NewSCMWebhookResource,
		r.NewObservabilityWebhookResource,
		r.NewCloudConnectionResource,
		r.NewServiceAccountResource,
		r.NewServiceWaitResource,
		r.NewWorkbenchResource,
		r.NewWorkbenchToolResource,
		r.NewWorkbenchCronResource,
		r.NewWorkbenchWebhookResource,
		r.NewMonitorResource,
		r.NewDashboardResource,
	}
}

func (p *PluralProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		ds.NewProjectDataSource,
		ds.NewClusterDataSource,
		ds.NewGitRepositoryDataSource,
		ds.NewGroupDataSource,
		ds.NewUserDataSource,
		ds.NewConfigDataSource,
		ds.NewPRAutomationDataSource,
		ds.NewInfrastructureStackDataSource,
		ds.NewServiceContextDataSource,
		ds.NewCloudConnectionDataSource,
		ds.NewPolicyDataSource,
		ds.NewBindingPolicyDataSource,
		ds.NewServiceDeploymentDataSource,
	}
}

func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &PluralProvider{version: version}
	}
}
