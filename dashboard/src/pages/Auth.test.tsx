import { describe, it, expect, vi, beforeEach } from "vitest";
import { render, screen, waitFor, fireEvent, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { renderWithChakra } from "../test/helpers";
import { AuthPage } from "./Auth";
import { DialogProvider } from "../components/Dialog";
import { ConfigContext } from "../hooks/useConfig";
import type { Config, ValidationError } from "../lib/types";
import * as api from "../api/client";

vi.mock("../api/client", async (importOriginal) => {
  const real = await importOriginal<typeof api>();
  return {
    ...real,
    getEnvVars: vi.fn().mockResolvedValue({ vars: {} }),
    putDotenv: vi.fn().mockResolvedValue({ message: "ok" }),
  };
});

const makeConfig = (): Config => ({
  version: 1,
  project: { name: "Test", description: "" },
  tables: {},
  auth: {
    jwt_expiry: "15m",
    refresh_token_expiry: "7d",
    allow_signup: null,
    allow_anonymous: null,
    redirect_urls: [],
    email: { verify_email: false, templates: {} },
    oauth: {},
  },
  storage: {},
  rpc: {},
  functions: {},
  providers: { email: null, storage: null },
  server: {
    port: 8080,
    max_body_size: "10MB",
    max_limit: 1000,
    cors: { origins: [] },
    timeouts: { request: "30s", db_query: "10s", upload: "60s", shutdown: "10s" },
  },
  database: { pool: { max: 25, min: 5, idle_timeout: "5m" } },
});

const CALLBACK_BASE = "https://app.test/auth/v1/callback/";

function renderAuth(config: Config, dotenvWritable = false, oauthCallbackBase = CALLBACK_BASE) {
  const save = vi.fn().mockResolvedValue(true);
  const ctx = {
    config,
    loading: false,
    error: null,
    checksum: "abc",
    saving: false,
    saveErrors: [] as ValidationError[],
    dotenvWritable,
    oauthCallbackBase,
    refresh: vi.fn(),
    save,
    updateConfig: vi.fn(),
  };
  const result = renderWithChakra(
    <ConfigContext.Provider value={ctx}>
      <MemoryRouter>
        <DialogProvider>
          <AuthPage />
        </DialogProvider>
      </MemoryRouter>
    </ConfigContext.Provider>
  );
  return { ...result, save };
}

describe("AuthPage", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(api.getEnvVars).mockResolvedValue({ vars: {} });
  });

  it("always shows JWT settings — auth is always on, no enable toggle", () => {
    renderAuth(makeConfig());
    expect(screen.getByText("JWT Settings")).toBeInTheDocument();
    expect(screen.getByDisplayValue("15m")).toBeInTheDocument();
    expect(screen.getByDisplayValue("7d")).toBeInTheDocument();
    expect(screen.queryByLabelText("Enable authentication")).not.toBeInTheDocument();
    expect(screen.queryByText("Auth is disabled")).not.toBeInTheDocument();
  });

  it("materializes defaults when config.auth is null", () => {
    const config = makeConfig();
    config.auth = null;
    renderAuth(config);
    expect(screen.getByText("JWT Settings")).toBeInTheDocument();
    expect(screen.getByDisplayValue("15m")).toBeInTheDocument();
  });

  it("shows OAuth provider toggles", () => {
    renderAuth(makeConfig());
    expect(screen.getByText("google")).toBeInTheDocument();
    expect(screen.getByText("github")).toBeInTheDocument();
  });

  it("shows email verification in the combined sign-up section", () => {
    renderAuth(makeConfig());
    expect(screen.getByText("Sign-up & verification")).toBeInTheDocument();
    expect(screen.getByText("Require email verification")).toBeInTheDocument();
  });

  it("renders nothing when config is null", () => {
    const ctx = {
      config: null,
      loading: true,
      error: null,
      checksum: "",
      saving: false,
      saveErrors: [] as ValidationError[],
      dotenvWritable: false, oauthCallbackBase: "",
      refresh: vi.fn(),
      save: vi.fn(),
      updateConfig: vi.fn(),
    };
    const { container } = render(
      <ConfigContext.Provider value={ctx}>
        <MemoryRouter>
          <DialogProvider>
            <AuthPage />
          </DialogProvider>
        </MemoryRouter>
      </ConfigContext.Provider>
    );
    expect(container.innerHTML).toBe("");
  });

  it("requests status for credential vars, even ones not yet saved in config", () => {
    renderAuth(makeConfig());
    expect(api.getEnvVars).toHaveBeenCalledWith(
      expect.arrayContaining([
        "INSTANCEZ_ENV_GOOGLE_CLIENT_SECRET",
        "INSTANCEZ_ENV_GITHUB_CLIENT_SECRET",
      ])
    );
  });

  it("requests status for ${VAR} refs found in saved OAuth settings", () => {
    const config = makeConfig();
    config.auth!.oauth.google = {
      client_id: "${MY_CUSTOM_CLIENT_ID}",
      client_secret: "${INSTANCEZ_ENV_GOOGLE_CLIENT_SECRET}",
    };
    renderAuth(config);
    expect(api.getEnvVars).toHaveBeenCalledWith(
      expect.arrayContaining(["MY_CUSTOM_CLIENT_ID"])
    );
  });

  it("renders literal OAuth settings as plain editable inputs, creds first", () => {
    const config = makeConfig();
    config.auth!.oauth.google = {
      client_id: "abc123",
      client_secret: "${INSTANCEZ_ENV_GOOGLE_CLIENT_SECRET}",
    };
    renderAuth(config);
    expect(screen.getByLabelText("Client ID")).toHaveValue("abc123");
    // Redirect URL is fixed and derived, shown read-only for copying.
    const redirect = screen.getByLabelText("Redirect URL");
    expect(redirect).toHaveValue(CALLBACK_BASE + "google");
    expect(redirect).toHaveAttribute("readonly");
    // one untitled section: no sub-headings, credential row first
    expect(screen.queryByText("Credentials")).not.toBeInTheDocument();
    expect(screen.queryByText("Settings")).not.toBeInTheDocument();
    const secret = screen.getByText("Client secret");
    const clientId = screen.getByLabelText("Client ID");
    expect(
      secret.compareDocumentPosition(clientId) & Node.DOCUMENT_POSITION_FOLLOWING
    ).toBeTruthy();
  });

  it("shows all three email template editors with default-subject placeholders", () => {
    renderAuth(makeConfig());
    expect(screen.getByText("Verification")).toBeInTheDocument();
    expect(screen.getByText("Magic link")).toBeInTheDocument();
    expect(screen.getByText("Password reset")).toBeInTheDocument();
    expect(screen.getByPlaceholderText("Confirm your email")).toBeInTheDocument();
    expect(screen.getByPlaceholderText("Your sign-in link")).toBeInTheDocument();
    expect(screen.getByPlaceholderText("Reset your password")).toBeInTheDocument();
  });

  it("reads template overrides from the backend's template keys", () => {
    const config = makeConfig();
    config.auth!.email = {
      verify_email: true,
      templates: {
        verification: { subject: "Custom verify subject", body: "b", body_file: "" },
      },
    };
    renderAuth(config);
    expect(screen.getByDisplayValue("Custom verify subject")).toBeInTheDocument();
  });

  it("hides the save bar again when an edit is undone", () => {
    const config = makeConfig();
    config.auth!.oauth.google = {
      client_id: "abc123",
      client_secret: "${INSTANCEZ_ENV_GOOGLE_CLIENT_SECRET}",
    };
    renderAuth(config);
    expect(screen.queryByRole("button", { name: /save changes/i })).not.toBeInTheDocument();
    fireEvent.change(screen.getByLabelText("Client ID"), { target: { value: "changed" } });
    expect(screen.getByRole("button", { name: /save changes/i })).toBeInTheDocument();
    fireEvent.change(screen.getByLabelText("Client ID"), { target: { value: "abc123" } });
    expect(screen.queryByRole("button", { name: /save changes/i })).not.toBeInTheDocument();
  });

  it("enabling a provider stages the secret as ${VAR} and settings as literals", async () => {
    renderAuth(makeConfig());
    await userEvent.click(screen.getByRole("switch", { name: /enable google/i }));
    expect(screen.getByText("INSTANCEZ_ENV_GOOGLE_CLIENT_SECRET")).toBeInTheDocument();
    expect(screen.getByLabelText("Client ID")).toHaveValue("");
    // The derived callback shows immediately, even before anything is saved.
    expect(screen.getByLabelText("Redirect URL")).toHaveValue(CALLBACK_BASE + "google");
  });

  // Guards the engine contract: OAuth lives under auth.oauth.<provider>, not as
  // a top-level auth.google. Writing the flat key gets rejected as an unknown
  // key by the engine's strict config decode.
  it("saves an enabled provider under auth.oauth, not as a top-level key", async () => {
    const { save } = renderAuth(makeConfig());
    await userEvent.click(screen.getByRole("switch", { name: /enable google/i }));
    await userEvent.click(screen.getByRole("button", { name: /save changes/i }));
    const saved = save.mock.calls[0]![0].auth;
    expect(saved.oauth.google).toMatchObject({
      client_secret: "${INSTANCEZ_ENV_GOOGLE_CLIENT_SECRET}",
    });
    // redirect_url is fixed/derived by the engine, never sent from the dashboard.
    expect(saved.oauth.google).not.toHaveProperty("redirect_url");
    expect(saved.google).toBeUndefined();
    expect(saved.github).toBeUndefined();
  });

  // Disabling drops the key entirely rather than leaving `google: null`, so the
  // emitted YAML carries no dead provider entry.
  it("removes the provider key from auth.oauth when disabled", async () => {
    const config = makeConfig();
    config.auth!.oauth.google = {
      client_id: "abc123",
      client_secret: "${INSTANCEZ_ENV_GOOGLE_CLIENT_SECRET}",
    };
    const { save } = renderAuth(config);
    await userEvent.click(screen.getByRole("switch", { name: /enable google/i }));
    await userEvent.click(screen.getByRole("button", { name: /save changes/i }));
    expect(save.mock.calls[0]![0].auth.oauth).not.toHaveProperty("google");
  });

  it("shows Google OAuth var names when Google is enabled", async () => {
    const config = makeConfig();
    config.auth!.oauth.google = {
      client_id: "${INSTANCEZ_GOOGLE_CLIENT_ID}",
      client_secret: "${INSTANCEZ_ENV_GOOGLE_CLIENT_SECRET}",
    };
    renderAuth(config);
    expect(screen.getByText("INSTANCEZ_GOOGLE_CLIENT_ID")).toBeInTheDocument();
    expect(screen.getByText("INSTANCEZ_ENV_GOOGLE_CLIENT_SECRET")).toBeInTheDocument();
  });

  it("shows a masked tail when getEnvVars returns set=true", async () => {
    vi.mocked(api.getEnvVars).mockResolvedValue({
      vars: { INSTANCEZ_GOOGLE_CLIENT_ID: { set: true, tail: "wxyz" } },
    });
    const config = makeConfig();
    config.auth!.oauth.google = {
      client_id: "${INSTANCEZ_GOOGLE_CLIENT_ID}",
      client_secret: "${INSTANCEZ_ENV_GOOGLE_CLIENT_SECRET}",
    };
    renderAuth(config);
    await waitFor(() => expect(screen.getByText("••••wxyz")).toBeInTheDocument());
  });

  it("shows dotenv input when dotenvWritable=true and provider is enabled", () => {
    const config = makeConfig();
    config.auth!.oauth.google = {
      client_id: "${INSTANCEZ_GOOGLE_CLIENT_ID}",
      client_secret: "${INSTANCEZ_ENV_GOOGLE_CLIENT_SECRET}",
    };
    renderAuth(config, true);
    for (const varName of [
      "INSTANCEZ_GOOGLE_CLIENT_ID",
      "INSTANCEZ_ENV_GOOGLE_CLIENT_SECRET",
    ]) {
      expect(screen.getByLabelText(varName)).toBeInTheDocument();
    }
  });

  it("shows friendly field labels for OAuth config rows", () => {
    const config = makeConfig();
    config.auth!.oauth.google = {
      client_id: "${INSTANCEZ_GOOGLE_CLIENT_ID}",
      client_secret: "${INSTANCEZ_ENV_GOOGLE_CLIENT_SECRET}",
    };
    renderAuth(config);
    expect(screen.getByText("Client ID")).toBeInTheDocument();
    expect(screen.getByText("Client secret")).toBeInTheDocument();
    expect(screen.getByText("Redirect URL")).toBeInTheDocument();
  });

  it("hides dotenv inputs when dotenvWritable=false", () => {
    const config = makeConfig();
    config.auth!.oauth.google = {
      client_id: "${INSTANCEZ_GOOGLE_CLIENT_ID}",
      client_secret: "${INSTANCEZ_ENV_GOOGLE_CLIENT_SECRET}",
    };
    renderAuth(config, false);
    expect(screen.queryByLabelText("INSTANCEZ_GOOGLE_CLIENT_ID")).not.toBeInTheDocument();
  });

  // ---------- Registration (allow_signup / allow_anonymous) ----------

  it("shows registration toggles: sign-up on, anonymous off when the flags are unset", () => {
    renderAuth(makeConfig());
    expect(screen.getByText("Sign-up & verification")).toBeInTheDocument();
    expect(screen.getByRole("switch", { name: "Allow public sign-up" })).toBeChecked();
    expect(screen.getByRole("switch", { name: "Allow anonymous sign-in" })).not.toBeChecked();
  });

  it("reflects allow_anonymous=true as the anonymous toggle being on", () => {
    const config = makeConfig();
    if (config.auth) config.auth.allow_anonymous = true;
    renderAuth(config);
    expect(screen.getByRole("switch", { name: "Allow anonymous sign-in" })).toBeChecked();
  });

  it("reflects allow_signup=false as the sign-up toggle being off", () => {
    const config = makeConfig();
    config.auth!.allow_signup = false;
    renderAuth(config);
    expect(screen.getByRole("switch", { name: "Allow public sign-up" })).not.toBeChecked();
  });

  it("disables the anonymous toggle when sign-up is off", () => {
    const config = makeConfig();
    config.auth!.allow_signup = false;
    renderAuth(config);
    expect(screen.getByRole("switch", { name: "Allow anonymous sign-in" })).toBeDisabled();
  });

  it("writes an explicit boolean when sign-up is toggled off", async () => {
    const { save } = renderAuth(makeConfig());
    await userEvent.click(screen.getByRole("switch", { name: "Allow public sign-up" }));
    await userEvent.click(screen.getByRole("button", { name: /save changes/i }));
    expect(save).toHaveBeenCalled();
    expect(save.mock.calls[0]![0].auth.allow_signup).toBe(false);
  });

  // ---------- Redirect URLs ----------

  it("lists configured redirect URLs", () => {
    const config = makeConfig();
    config.auth!.redirect_urls = ["https://app.example.com"];
    renderAuth(config);
    expect(screen.getByDisplayValue("https://app.example.com")).toBeInTheDocument();
  });

  it("flags an invalid redirect origin", () => {
    const config = makeConfig();
    config.auth!.redirect_urls = ["app.example.com"];
    renderAuth(config);
    expect(screen.getByText(/absolute http\(s\) origin/i)).toBeInTheDocument();
  });

  it("adds an empty redirect URL row when clicking add", async () => {
    renderAuth(makeConfig());
    expect(screen.queryByLabelText("Redirect URL 1")).not.toBeInTheDocument();
    await userEvent.click(screen.getByRole("button", { name: /add redirect url/i }));
    expect(screen.getByLabelText("Redirect URL 1")).toBeInTheDocument();
  });

  it("saves a typed redirect URL into the payload", async () => {
    const { save } = renderAuth(makeConfig());
    await userEvent.click(screen.getByRole("button", { name: /add redirect url/i }));
    await userEvent.type(screen.getByLabelText("Redirect URL 1"), "https://app.example.com");
    await userEvent.click(screen.getByRole("button", { name: /save changes/i }));
    expect(save.mock.calls[0]![0].auth.redirect_urls).toEqual(["https://app.example.com"]);
  });

  it("removes a redirect URL from the payload", async () => {
    const config = makeConfig();
    config.auth!.redirect_urls = ["https://a.example.com", "https://b.example.com"];
    const { save } = renderAuth(config);
    await userEvent.click(screen.getByRole("button", { name: /remove redirect url 1/i }));
    await userEvent.click(screen.getByRole("button", { name: /save changes/i }));
    expect(save.mock.calls[0]![0].auth.redirect_urls).toEqual(["https://b.example.com"]);
  });

  it("drops blank redirect URL rows on save", async () => {
    const config = makeConfig();
    config.auth!.redirect_urls = ["https://app.example.com"];
    const { save } = renderAuth(config);
    // Add a second, empty row, then save without filling it.
    await userEvent.click(screen.getByRole("button", { name: /add redirect url/i }));
    await userEvent.click(screen.getByRole("button", { name: /save changes/i }));
    expect(save.mock.calls[0]![0].auth.redirect_urls).toEqual(["https://app.example.com"]);
  });

  // ---------- Round-trip preservation ----------

  it("preserves allow_signup/allow_anonymous/redirect_urls across an unrelated edit", async () => {
    const config = makeConfig();
    config.auth!.allow_signup = false;
    config.auth!.allow_anonymous = false;
    config.auth!.redirect_urls = ["https://app.example.com"];
    const { save } = renderAuth(config);
    fireEvent.change(screen.getByDisplayValue("15m"), { target: { value: "30m" } });
    await userEvent.click(screen.getByRole("button", { name: /save changes/i }));
    const saved = save.mock.calls[0]![0].auth;
    expect(saved.allow_signup).toBe(false);
    expect(saved.allow_anonymous).toBe(false);
    expect(saved.redirect_urls).toEqual(["https://app.example.com"]);
    expect(saved.jwt_expiry).toBe("30m");
  });
});

describe("AuthPage header", () => {
  it("has no summary line or quick-link nav", () => {
    renderAuth(makeConfig());
    expect(screen.queryByTestId("signup-summary")).toBeNull();
    expect(screen.queryByRole("navigation", { name: "Auth sections" })).toBeNull();
  });

  it("toggles beside a label show no On/Off word", () => {
    renderAuth(makeConfig());
    expect(screen.getAllByRole("switch").length).toBeGreaterThan(0);
    expect(screen.queryByText("On")).toBeNull();
    expect(screen.queryByText("Off")).toBeNull();
  });
});

const withOrigins = (origins: string[]): Config => {
  const config = makeConfig();
  return { ...config, server: { ...config.server, cors: { origins } } };
};

describe("AuthPage CORS origins", () => {
  it("sits right after Redirect URLs", () => {
    renderAuth(makeConfig());
    const after = (a: string, b: string) => screen.getByText(a).compareDocumentPosition(screen.getByText(b)) & Node.DOCUMENT_POSITION_FOLLOWING;
    expect(after("Redirect URLs", "CORS Origins")).toBeTruthy();
    expect(after("CORS Origins", "Email Templates")).toBeTruthy();
  });

  it("shows existing CORS origins", () => {
    renderAuth(withOrigins(["https://acme.com"]));
    expect(screen.getByDisplayValue("https://acme.com")).toBeInTheDocument();
  });

  it("adds an origin and saves the cleaned list", async () => {
    const { save } = renderAuth(withOrigins([]));
    fireEvent.click(screen.getByText("Add origin"));
    fireEvent.change(screen.getByLabelText("CORS origin 1"), {
      target: { value: "https://app.example.com" },
    });
    fireEvent.click(await screen.findByText("Save Changes"));
    expect(save.mock.calls[0]?.[0]?.server.cors.origins).toEqual(["https://app.example.com"]);
  });

  it("flags an invalid origin", () => {
    renderAuth(withOrigins([]));
    fireEvent.click(screen.getByText("Add origin"));
    fireEvent.change(screen.getByLabelText("CORS origin 1"), {
      target: { value: "not-a-url" },
    });
    expect(screen.getByText(/Enter an absolute http\(s\) origin/)).toBeInTheDocument();
  });

  it("removes an origin from the list", () => {
    renderAuth(withOrigins(["https://acme.com", "https://app.acme.com"]));
    fireEvent.click(screen.getByLabelText("Remove CORS origin 1"));
    expect(screen.queryByDisplayValue("https://acme.com")).not.toBeInTheDocument();
    expect(screen.getByDisplayValue("https://app.acme.com")).toBeInTheDocument();
  });

  it("drops a blank added row on save instead of persisting an empty entry", async () => {
    const { save } = renderAuth(withOrigins(["https://acme.com"]));
    // Adding a row (even unfilled) surfaces the save bar, matching the
    // redirect-URL editor's behavior.
    fireEvent.click(screen.getByText("Add origin"));
    fireEvent.click(await screen.findByText("Save Changes"));
    expect(save.mock.calls[0]?.[0]?.server.cors.origins).toEqual(["https://acme.com"]);
  });

  it("hides the save bar when there are no pending changes", () => {
    renderAuth(withOrigins(["https://acme.com"]));
    expect(screen.queryByText("Save Changes")).not.toBeInTheDocument();
  });

  it("renders and saves when the config has no CORS origins (null from an unset block)", async () => {
    const config = withOrigins([]);
    (config.server.cors as { origins: string[] | null }).origins = null;
    const { save } = renderAuth(config);
    fireEvent.click(screen.getByText("Add origin"));
    fireEvent.change(screen.getByLabelText("CORS origin 1"), { target: { value: "https://acme.com" } });
    fireEvent.click(await screen.findByText("Save Changes"));
    expect(save.mock.calls[0]?.[0]?.server.cors.origins).toEqual(["https://acme.com"]);
  });

  it("saves origins without writing an auth block when auth was never configured", async () => {
    const config = { ...withOrigins([]), auth: null };
    const { save } = renderAuth(config);
    fireEvent.click(screen.getByText("Add origin"));
    fireEvent.change(screen.getByLabelText("CORS origin 1"), { target: { value: "*" } });
    fireEvent.click(await screen.findByText("Save Changes"));
    expect(save.mock.calls[0]?.[0]?.auth).toBeNull();
    expect(save.mock.calls[0]?.[0]?.server.cors.origins).toEqual(["*"]);
  });

  it("leaves the server block alone when only auth changes", async () => {
    const config = withOrigins(["https://acme.com"]);
    const { save } = renderAuth(config);
    fireEvent.click(screen.getByText("Add redirect URL"));
    fireEvent.click(await screen.findByText("Save Changes"));
    expect(save.mock.calls[0]?.[0]?.server).toBe(config.server);
  });
});

