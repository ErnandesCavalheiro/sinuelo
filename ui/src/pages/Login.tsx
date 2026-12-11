import { useState } from "react";

import { api, auth } from "../api";

export function Login({ onDone }: { onDone: () => void }) {
  const [key, setKey] = useState("");
  const [error, setError] = useState<string>();
  const [busy, setBusy] = useState(false);

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError(undefined);
    auth.set(key.trim());
    try {
      await api.runs({ limit: 1 });
      onDone();
    } catch (err) {
      auth.clear();
      setError((err as Error).message === "invalid API key" ? "That key was not accepted." : (err as Error).message);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="login">
      <form className="card card-pad stack" onSubmit={submit}>
        <div>
          <span className="brand-mark" style={{ width: 34, height: 34, borderRadius: 9 }} />
          <h1>Sign in to Sinuelo</h1>
          <p className="ink2" style={{ margin: 0 }}>
            Paste an API key. It stays in this browser and is sent only to this server.
          </p>
        </div>
        <input className="input" type="password" autoFocus placeholder="sk_…" value={key} onChange={(e) => setKey(e.target.value)} aria-label="API key" />
        {error && <div className="error-box">{error}</div>}
        <button className="btn primary" disabled={!key.trim() || busy}>
          {busy ? "Checking…" : "Continue"}
        </button>
        <p className="help dim" style={{ margin: 0, fontSize: 13 }}>
          Create one with <code>sinuelo tenant create --name you</code>. With <code>sinuelo dev</code> on this machine you are signed in automatically.
        </p>
      </form>
    </div>
  );
}
