// TypeScript types matching domain.Config from the Go backend

export interface Config {
  version: number;
  project: Project;
  server: ServerConfig;
  database: DatabaseConfig;
  providers: Providers;
  auth: Auth | null;
  tables: Record<string, Table>;
  storage: Record<string, Bucket>;
  rpc: Record<string, RpcFunction>;
  functions: Record<string, CodeFunction>;
  functions_bundle?: string;
  _checksum?: string;
}

export interface Project {
  name: string;
  description: string;
}

export interface ServerConfig {
  port: number;
  cors: CORS;
  timeouts: Timeouts;
  max_body_size: string;
  max_limit: number;
}

export interface DatabaseConfig {
  pool: PoolConfig;
}

export interface CORS {
  origins: string[];
}

export interface Timeouts {
  request: string;
  db_query: string;
  upload: string;
  shutdown: string;
}

export interface PoolConfig {
  max: number;
  min: number;
  idle_timeout: string;
}

export interface EmailProviderConfig {
  type: string;
  api_key: string;
  default_from_email: string;
}

export interface StorageProviderConfig {
  type: string;
  bucket: string;
  region: string;
  access_key_id: string;
  secret_access_key: string;
  endpoint: string;
  path: string;
}

export interface Providers {
  email: EmailProviderConfig | null;
  storage: StorageProviderConfig | null;
}

export interface Auth {
  jwt_expiry: string;
  refresh_token_expiry: string;
  // null means "unset" (the server defaults both to allowed). The dashboard
  // writes an explicit boolean once the toggle is touched.
  allow_signup: boolean | null;
  allow_anonymous: boolean | null;
  redirect_urls: string[];
  email: AuthEmail | null;
  // Keyed by provider name (google, github, …), mirroring the engine's
  // map[string]*OAuthProvider. A key that's absent (or null) means disabled.
  oauth: Record<string, OAuthProvider | null>;
}

export interface AuthEmail {
  verify_email: boolean;
  templates: Record<string, EmailTemplate>;
}

export interface EmailTemplate {
  subject: string;
  body: string;
  body_file: string;
}

export interface OAuthProvider {
  client_id: string;
  client_secret: string;
}

export interface Table {
  schema?: string;
  fields: Field[];
  indexes: Index[];
  /** Explicit RLS switch; unset means "on iff rls has policies". */
  rls_enabled?: boolean;
  rls: RLSPolicy[];
  /** Absent means off; `true` or `{old}` means postgres_changes is on. */
  realtime?: boolean | { old?: "pk" | "full" };
  /** Previous table name, so the migrator renames instead of dropping. */
  renamed_from?: string;
}

export interface Field {
  name: string;
  type: string;
  primary_key?: boolean;
  required?: boolean;
  unique?: boolean;
  default?: unknown;
  enum?: string[];
  pattern?: string;
  min?: number | null;
  max?: number | null;
  check?: string;
  foreign_key?: ForeignKey | null;
  ref?: string;
  on_delete?: string;
  /** Previous column name, so the migrator renames instead of dropping. */
  renamed_from?: string;
  auto_updated_at?: boolean;
  immutable?: boolean;
}

export interface ForeignKey {
  references: string;
  on_delete: string;
}

export interface Index {
  columns: string[];
  unique: boolean;
  where: string;
  method?: string;
}

export interface RLSPolicy {
  operations: string[];
  using?: string;
  with_check?: string;
  type?: string; // "permissive" (default) | "restrictive"
}

export interface Bucket {
  max_size: string;
  types: string[];
  public: boolean;
  rls: RLSPolicy[];
}

export interface RpcFunction {
  description: string;
  auth_required: boolean;
  language: string;
  volatility: string;
  security: string;
  args: FuncArg[];
  body: string;
  returns: FuncReturn;
}

export interface CodeFunction {
  runtime: string;
  file: string;
  auth_required: boolean;
  timeout?: string;
  env?: Record<string, string>;
}

export interface FuncArg {
  name: string;
  type: string;
  required: boolean;
  default?: unknown;
}

export interface FuncReturn {
  type: string;
}

// API response types

export interface StatsResponse {
  storage: Record<string, { object_count: number; total_bytes: number }>;
}

export interface DiffResponse {
  statements: string[];
  is_destructive: boolean;
}

export interface ValidationError {
  path: string;
  message: string;
  suggestion?: string;
}

export type VetSeverity = "critical" | "high" | "medium" | "low" | "info";

export interface VetFinding {
  rule: string;
  severity: VetSeverity;
  path: string;
  line: number;
  title: string;
  message: string;
  fix: string;
  /** The config change that resolves the finding; absent when the right change depends on the app. */
  edit?: VetEdit;
}

/** `path` holds object keys and array indexes; `remove` deletes the value there instead of setting it, and `value` is then the value expected there. */
export interface VetEdit {
  path: (string | number)[];
  value: unknown;
  remove?: boolean;
}

export interface VetReport {
  findings: VetFinding[];
  counts: Record<VetSeverity, number>;
  /** Absent on older servers. */
  checks?: { total: number; passed: number };
}

export type ConfigStatus = {
  status: "ok" | "drift" | "unknown";
  config_source: string;
  running: { checksum: string; applied_at: string };
  source: { checksum: string; last_seen_at: string };
  last_error: string | null;
  dashboard_mode: "disabled" | "readonly" | "readwrite";
  dotenv_writable?: boolean;
  /** True when the config spans several files (include:) and cannot be saved from the dashboard. */
  read_only?: boolean;
  /** Fixed OAuth callback prefix; append a provider name for the redirect_uri to paste into the provider console. */
  oauth_callback_base?: string;
};

export interface SqlResult {
  // Postgres/Go returns null (not []) for a zero-row or non-SELECT result;
  // callers normalize with ?? before mapping.
  columns: string[] | null;
  rows: unknown[][] | null;
  row_count: number | null;
}

// Storage explorer — Size/Type read from `metadata` (exact Supabase keys).
export interface StorageObject {
  name: string;
  id: string;
  updated_at: string;
  metadata: ({ size?: number; mimetype?: string } & Record<string, unknown>) | null;
}

export interface StorageFolder {
  name: string;
  key: string;
}

export interface StorageListResult {
  folders: StorageFolder[];
  objects: StorageObject[];
  has_next: boolean;
  next_cursor?: string;
}

export interface AdminUser {
  id: string;
  email: string;
  email_confirmed_at: string;
  banned_until: string;
  last_sign_in_at: string;
  app_metadata: Record<string, unknown>;
  user_metadata: Record<string, unknown>;
  created_at: string;
  updated_at: string;
}
