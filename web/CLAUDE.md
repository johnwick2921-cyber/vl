# web/ — React + TypeScript + Vite frontend

## Stack

React 18 + TypeScript + Vite + TailwindCSS. SWR for data fetching. Lucide-react for icons. Routing in `web/src/router/`.

## Dev server

- `npm run dev` — port 3000, proxies `/api` to `localhost:8080` (Go backend)
- `npm run build` — production build to `web/dist/` (Go server does NOT serve frontend; nginx is used in Docker/prod, Vite dev server in development)
- `npm run lint` / `npm run format`
- Proxy config: `vite.config.ts`

## 4 control surfaces (the user-facing system)

1. `pages/SettingsPage.tsx` — **Config** (AI models + exchanges + telegram + account)
2. `pages/TraderDashboardPage.tsx` — **Dashboard** (positions, decisions, P&L, charts)
3. `pages/StrategyStudioPage.tsx` — **Strategy** editor (coin source + indicators + risk + prompt)
4. `pages/AgentChatPage.tsx` — **AgentBeta** (VL chat with tool-use)

## Other pages

Updates (`UpdatesPage`), Friends, Guide and FAQ. Routes live in `router/paths.ts`.

## i18n

- `i18n/translations.ts` (main, large)
- `i18n/strategy-translations.ts` (strategy editor specifics)
- Three languages: `en`, `zh`, `id`. Every new label needs all three.

## Component patterns

- Modals use `web/src/components/trader/*Modal.tsx` (step-indicator pattern in ExchangeConfigModal)
- Charts: `components/charts/ChartTabs.tsx` wraps `EquityChart` + `AdvancedChart`
- DecisionCard renders AI decisions with collapsible reasoning/prompt sections
- HeaderBar has BOTH desktop nav (~80-150) AND mobile nav (~450-510) — edit both when changing nav

## State

- `useAuth()` from `contexts/AuthContext` — user/token/logout
- `useLanguage()` — language switching
- SWR for server state (positions, decisions, etc.)
- Per-trader data scoped via query params (`?trader=<slug>`)

## Dev Environment Gotchas

### Vite HMR stale module cache (Playwright verification trap)

**Symptom:** A frontend fix lands cleanly in the source file, `npm run build` succeeds, TypeScript compiles — but the running browser still shows the old behavior (e.g. console warning that should be gone, label that should have changed).

**Cause:** Vite's HMR module cache may serve a stale version of the `.tsx` file. Diagnostic: in the browser console or network tab, the `.tsx` URL returns HTTP 500 instead of 200, serving the cached old module.

**Workaround (in order of preference):**

1. Hard-reload the browser tab: `Ctrl+Shift+R` (`Cmd+Shift+R` on Mac).
2. Restart the Vite dev server:
   ```bash
   # stop only the dev server you started; vl-web.service also runs one on :3000
   cd web && npm run dev > /tmp/frontend.log 2>&1 &
   ```
3. Move the Vite cache directory away (never delete it: root CLAUDE.md, THE ONE RULE):
   ```bash
   mkdir -p ~/trash/$(date +%F) && mv web/node_modules/.vite ~/trash/$(date +%F)/vite-cache-$(date +%H%M%S)
   ```

**Diagnostic command:**

```bash
# Check if Vite is serving the file correctly
curl -sI http://localhost:3000/src/components/path/to/file.tsx
# Expected: HTTP 200
# Stale cache: HTTP 500
```

**For Playwright verification agents:** if a fix appears to not have landed but `git diff` confirms the source change is present and `npm run build` succeeds, ALWAYS hard-reload the browser (use `mcp__playwright__browser_press_key(key='F5')` or navigate with a cache-busting query param) before flagging the test as FAIL. Many false-negatives trace to this.
