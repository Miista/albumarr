const STATUS_LABELS = {
  available: 'In library',
  pending: 'Pending approval',
};

// MusicBrainz answers about one search a second, so wait for a pause in the
// typing rather than searching on every few keystrokes.
const DEBOUNCE_MS = 600;
const SWIPE_W = 96; // how far a row slides to show its Delete button
const MIN_QUERY = 2;
const PLAYLIST_FIRST = 50; // tracks a playlist preview lists before "Show all"
const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
// LINK is something pasted rather than typed: an address, or Apple's itunes:/applemusic: URIs.
// What kind of link it is, is SoulSync's own detection's to say (vendor/soulsync-url-detect.js).
const LINK = /^(?:https?:\/\/|www\.|itunes:|applemusic:)|(?:^|[./])(?:spotify\.com|deezer\.com|deezer\.page\.link|apple\.com|youtube\.com|youtu\.be)\//i;

// api is fetch, except that a 401 (the sign-in ended) reloads the page, which the
// login gate sends through sign-in and back again.
function api(url, opts) {
  return fetch(url, opts).then((res) => {
    if (res.status === 401) location.reload();
    return res;
  });
}

// The pages other than search have their own hash; search keeps the query string.
const HASHES = { requests: '#/requests', issues: '#/issues', settings: '#/settings', account: '#/account' };
const PAGE_OF_HASH = { '#/requests': 'requests', '#/approvals': 'requests', '#/issues': 'issues', '#/settings': 'settings', '#/settings/users': 'settings', '#/settings/notifications': 'settings', '#/account': 'account' };
const TAB_OF_HASH = { '#/settings/users': 'users', '#/settings/notifications': 'notifications' };
const HASH_OF_TAB = { soulsync: '#/settings', notifications: '#/settings/notifications', users: '#/settings/users' };

// The theme: 'auto' follows the device, 'light' and 'dark' are a choice. <html data-theme> always
// holds what is shown (light or dark); the head sets it before the first paint, and this keeps
// it in step with the choice and, on Auto, with the device.
const THEME_KEY = 'soulseerr-theme';

function storedTheme() {
  try {
    const t = localStorage.getItem(THEME_KEY);
    return t === 'light' || t === 'dark' ? t : 'auto';
  } catch (e) {
    return 'auto';
  }
}

function applyTheme(mode) {
  const t = mode === 'light' || mode === 'dark' ? mode : matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark';
  document.documentElement.dataset.theme = t;
  const c = document.querySelector('meta[name=theme-color]');
  if (c) c.content = t === 'light' ? '#f4f4f8' : '#0a0b0f';
}

function App() {
  // Kept out of the reactive scope: timers and the in-flight counters have no
  // reason to trigger a re-render.
  let timer = null;
  let seq = 0;
  const ownedAsking = new Set(); // album ids whose ownership question is in flight
  let detailSeq = 0;
  let artistSeq = 0;

  return {
    query: '',
    shownQuery: '',
    albums: [],
    libraryOk: true,
    owned: {}, // album id -> { have, total, complete } from SoulSync, or null when unknown
    hasMore: false,
    nextOffset: 0,
    loadingMore: false,
    moreError: '',
    loading: false,
    searched: false,
    error: '',

    // artists: matches for the search, and the artist page being browsed
    artistHits: [],
    artistHitsLoading: false, // the artist row is still being fetched: show placeholders
    artist: null, // { id, name, disambiguation, type, albums, libraryOk } once loading starts
    artistLoading: false,
    artistError: '',
    artistGroup: 'albums', // albums | eps | singles | more

    theme: storedTheme(), // auto | light | dark
    selected: null, // the card (or just { id }) of the album page that is open
    coverLoaded: false, // the album page's larger cover has arrived
    tabURL: {}, // page -> the address you left it at (query and hash), to return to
    albumCtx: { from: 'search', artist: '' }, // where the album page was opened from; it is in the address too, so a reload or a pasted link keeps it
    albumScroll: 0, // where the page it was opened from was scrolled to
    detail: null,
    detailLoading: false,
    detailError: '',
    requesting: false,
    requestNote: '',
    requestError: '',
    // the request dialog: which tracks of the open album are ticked
    reqDialog: false,
    picked: {}, // recording ID -> true

    // a pasted playlist link: what SoulSync read from it, and asking for it
    linkMode: false, // the search box holds a link, so it shows a playlist, not search results
    pl: null, // POST /api/playlist/preview
    plAll: false, // the whole track list is shown, not just the first PLAYLIST_FIRST
    plLink: null, // what the link detection made of the link, sent again with the request
    plLoading: false,
    plError: '',
    plRequesting: false,
    plNote: '',
    plRequestError: '',

    // --- settings page ---

    page: 'search',
    settingsTab: 'soulsync', // soulsync | notifications | users
    me: null, // GET /api/me: who is signed in and what they may do

    // requests: a person's own, or everyone's for approvers and admins
    reqs: [],
    reqsLoaded: false,
    reqsError: '',
    sort: 'recent', // recent | modified
    filter: 'all', // all | pending | approved | failed | declined
    menuOpen: false,
    pendingCount: 0,
    notice: '',
    busy: {}, // request id -> an approve/decline is in flight
    rowError: {}, // request id -> why the last one failed
    declining: null, // the request id whose decline form is open
    deleting: null, // the request id waiting for the second press of Delete
    swiped: null, // the request id whose row is slid open to show Delete (touch)
    swipedAt: 0,
    drag: null, // a swipe in progress: { id, x0, y0, dx, base, active }
    declineReason: '',

    // Issues (admins)
    issues: [],
    issuesLoaded: false,
    issuesError: '',
    issuesChecking: false,
    issueCount: 0,

    // Settings -> Users (admins)
    users: [],
    usersLoaded: false,
    usersError: '',
    userBusy: {},
    // SoulSync profiles a person's playlists can be made in (GET /api/soulsync/profiles)
    soulProfiles: { enabled: false, profiles: [], matches: {} },

    // Notifications (admins): the ntfy server and the shared channel
    // SoulSync (admins): where it is and the key
    scfg: null, // GET /api/soulsync
    serror: '',
    sform: null,
    stesting: false,
    stest: null,
    ssaving: false,
    sstate: '',
    ssaveError: '',

    ncfg: null, // GET /api/notifications
    nerror: '',
    nform: null,
    ntesting: false,
    ntest: null,
    nsaving: false,
    nstate: '',
    nsaveError: '',

    // Account (everyone): where I hear about my own requests
    acct: null, // GET /api/me/notifications
    acctError: '',
    aform: { topic: '', types: [] },
    asaving: false,
    astate: '',
    asaveError: '',
    atesting: false,
    atest: null,

    go(page) {
      // Each tab keeps its place, like the tabs of a phone app: leaving one remembers where in
      // it you were (a search, an artist, an open album, a settings tab), and coming back by
      // the tab returns to it. Pressing the tab you are already on goes to its top instead.
      const leaving = this.page;
      if (page !== leaving) this.tabURL[leaving] = location.search + location.hash;
      const saved = page !== leaving ? this.tabURL[page] : '';

      // An open album page is left without touching the history: close() goes Back, which
      // is asynchronous and would land on the page behind the album (the artist's, say)
      // after this has already moved on. The move below pushes its own entry.
      const wasOpen = !!this.selected;
      if (wasOpen) {
        detailSeq++;
        this.selected = null;
      }
      if (saved && saved !== location.search + location.hash) {
        history.pushState(null, '', location.pathname + saved);
        this.syncFromHash();
        if (this.page !== page) this.showPage(page);
        return;
      }
      if (page === 'search') {
        // The Search tab is also the way out of an artist's page.
        if (this.artist && this.page === 'search') {
          this.leaveArtist(true);
          return;
        }
        this.artist = null;
      }
      if (page === this.page && !wasOpen) return;
      history.pushState(null, '', location.pathname + (HASHES[page] || location.search));
      this.showPage(page);
    },

    showPage(page) {
      this.page = page;
      this.notice = '';
      this.declining = null;
      this.deleting = null;
      if (this.me) this.enter();
    },

    // mayView: which pages a role gets. The server enforces the same on every route;
    // this only keeps someone from landing on a page they cannot use.
    mayView(page) {
      if (!this.me || this.me.role === 'none') return false;
      if (page === 'settings' || page === 'issues') return this.me.role === 'admin';
      return true;
    },

    // enter loads what the current page shows, once it is known who is looking.
    enter() {
      const page = this.page;
      if (page !== 'search' && !this.mayView(page)) {
        history.replaceState(null, '', location.pathname);
        this.page = 'search';
        return;
      }
      if (page === 'settings') {
        this.loadUsers();
        this.loadNotifications();
        this.loadSoulSync();
      } else if (page === 'account') {
        this.loadAccount();
      } else if (page === 'requests') {
        this.loadRequests();
      } else if (page === 'issues') {
        this.loadIssues(false);
      }
    },

    // mayRequest: anyone let in may ask. What happens next depends on who asks (see
    // canApprove): an approver's request goes straight to SoulSync, a user's waits.
    mayRequest() {
      return !!this.me && this.me.role !== 'none' && !!this.me.requests_enabled;
    },

    mayRequestPlaylist() {
      return !!this.me && this.me.role !== 'none' && !!this.me.playlists_enabled;
    },

    canApprove() {
      return !!this.me && (this.me.role === 'approver' || this.me.role === 'admin');
    },

    goSettingsTab(tab) {
      if (tab === this.settingsTab) return;
      this.settingsTab = tab;
      history.pushState(null, '', location.pathname + HASH_OF_TAB[tab]);
    },

    // openLink follows an Issues link to the settings tab that can fix it.
    openLink(link) {
      if (this.selected) this.close();
      if (!link.startsWith('#/settings')) return this.go('issues');
      this.settingsTab = TAB_OF_HASH[link] || 'soulsync';
      history.pushState(null, '', location.pathname + link);
      this.showPage('settings');
    },

    // ---- Settings -> SoulSync ----
    //
    // Where SoulSync is and the key soulseerr uses with it. The key never comes to
    // the page: its field starts empty, and empty means keep the saved one. A new
    // address needs the key typed again; the server refuses otherwise.

    slock(key) {
      return this.scfg && this.scfg.locks ? this.scfg.locks['soulsync.' + key] : null;
    },

    slockText(key) {
      const l = this.slock(key);
      if (!l) return '';
      if (l.reason === 'env') return 'Managed by ' + l.env_var;
      if (l.reason === 'paired') return 'Locked with ' + l.env_var;
      return 'Read-only';
    },

    async loadSoulSync() {
      this.serror = '';
      try {
        const res = await api('/api/soulsync', { cache: 'no-store' });
        if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
        this.applySoulSync(await res.json());
        if (this.scfg.configured && !this.stest) this.testSoulSync(true);
      } catch (e) {
        this.serror = e.message;
      }
    },

    applySoulSync(c) {
      this.scfg = c;
      this.sform = { url: c.values.url, api_key: '' };
    },

    schanges() {
      if (!this.scfg || !this.sform) return {};
      const out = {};
      if (!this.slock('url') && this.sform.url.trim() !== this.scfg.values.url) out.url = this.sform.url.trim();
      if (!this.slock('api_key') && this.sform.api_key.trim() !== '') out.api_key = this.sform.api_key.trim();
      return out;
    },

    sdirty() {
      return Object.keys(this.schanges()).length > 0;
    },

    sbar() {
      if (this.sstate === 'failed') return { cls: 'failed', msg: this.ssaveError };
      if (this.ssaving) return { cls: 'dirty', msg: 'Saving…' };
      if (this.sstate === 'saved') return { cls: 'saved', msg: 'Settings saved' };
      if (this.sdirty()) return { cls: 'dirty', msg: 'You have unsaved changes' };
      return { cls: '', msg: '' };
    },

    sdiscard() {
      if (!this.scfg) return;
      this.applySoulSync(this.scfg);
      this.sstate = '';
      this.ssaveError = '';
    },

    async saveSoulSync() {
      const body = this.schanges();
      if (this.ssaving || !Object.keys(body).length) return;
      this.ssaving = true;
      this.sstate = '';
      try {
        this.applySoulSync(await this.send('/api/soulsync', body));
        this.sstate = 'saved';
        setTimeout(() => { if (this.sstate === 'saved') this.sstate = ''; }, 3000);
        this.stest = null;
        if (this.scfg.configured) this.testSoulSync(true);
        this.loadIssues(true, true);
        this.loadMe(); // what may be requested follows SoulSync being there
      } catch (e) {
        this.ssaveError = e.message;
        this.sstate = 'failed';
      } finally {
        this.ssaving = false;
      }
    },

    // loadMe refreshes what the signed-in person may do, without leaving the page.
    async loadMe() {
      try {
        const res = await api('/api/me', { cache: 'no-store' });
        if (res.ok) this.me = await res.json();
      } catch (e) {
        /* the page keeps what it had */
      }
    },

    // testSoulSync tries what is on the page without saving it; empty fields are
    // the saved values. quiet is the check on opening the tab.
    async testSoulSync(quiet) {
      if (this.stesting || !this.sform) return;
      this.stesting = true;
      if (!quiet) this.stest = null;
      try {
        this.stest = await this.send('/api/soulsync/test', { url: this.sform.url.trim(), api_key: this.sform.api_key.trim() });
      } catch (e) {
        this.stest = { ok: false, message: e.message };
      } finally {
        this.stesting = false;
      }
    },

    // ---- Settings -> Notifications ----

    nlock(key) {
      return this.ncfg && this.ncfg.locks ? this.ncfg.locks['notifications.' + key] : null;
    },

    nlockText(key) {
      const l = this.nlock(key);
      if (!l) return '';
      if (l.reason === 'env') return 'Managed by ' + l.env_var;
      if (l.reason === 'paired') return 'Locked with ' + l.env_var;
      return 'Read-only';
    },

    async loadNotifications() {
      this.nerror = '';
      try {
        const res = await api('/api/notifications', { cache: 'no-store' });
        if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
        this.applyNotifications(await res.json());
      } catch (e) {
        this.nerror = e.message;
      }
    },

    // Secrets never come to the page: their fields start empty, and empty means keep.
    applyNotifications(c) {
      this.ncfg = c;
      const v = c.values;
      this.nform = {
        enabled: v.enabled, url: v.url, topic: v.topic, tags: v.tags, auth: v.auth,
        username: v.username, password: '', token: '', priority: v.priority,
        embed_poster: v.embed_poster, types: (v.types || []).slice(), app_url: v.app_url,
      };
    },

    sameSet(a, b) {
      return a.length === b.length && a.every((x) => b.includes(x));
    },

    nchanges() {
      if (!this.ncfg || !this.nform) return {};
      const v = this.ncfg.values;
      const f = this.nform;
      const out = {};
      const text = (k) => { if (!this.nlock(k) && f[k].trim() !== v[k]) out[k] = f[k].trim(); };
      for (const k of ['url', 'topic', 'tags', 'username', 'app_url']) text(k);
      if (!this.nlock('auth') && f.auth !== v.auth) out.auth = f.auth;
      for (const k of ['enabled', 'embed_poster']) if (!this.nlock(k) && f[k] !== v[k]) out[k] = f[k];
      if (!this.nlock('priority') && Number(f.priority) !== v.priority) out.priority = Number(f.priority);
      if (!this.nlock('password') && f.password !== '') out.password = f.password;
      if (!this.nlock('token') && f.token !== '') out.token = f.token;
      if (!this.nlock('types') && !this.sameSet(f.types, v.types)) out.types = f.types.slice();
      return out;
    },

    ndirty() {
      return Object.keys(this.nchanges()).length > 0;
    },

    nbar() {
      if (this.nstate === 'failed') return { cls: 'failed', msg: this.nsaveError };
      if (this.nsaving) return { cls: 'dirty', msg: 'Saving…' };
      if (this.nstate === 'saved') return { cls: 'saved', msg: 'Settings saved' };
      if (this.ndirty()) return { cls: 'dirty', msg: 'You have unsaved changes' };
      return { cls: '', msg: '' };
    },

    ndiscard() {
      if (!this.ncfg) return;
      this.applyNotifications(this.ncfg);
      this.nstate = '';
      this.nsaveError = '';
    },

    toggleType(list, id, on) {
      const i = list.indexOf(id);
      if (on && i < 0) list.push(id);
      if (!on && i >= 0) list.splice(i, 1);
    },

    async saveNotifications() {
      const body = this.nchanges();
      if (this.nsaving || !Object.keys(body).length) return;
      this.nsaving = true;
      this.nstate = '';
      try {
        const res = await api('/api/notifications', {
          method: 'POST',
          headers: { 'X-Soulseerr': '1', 'Content-Type': 'application/json' },
          body: JSON.stringify({ ntfy: body }),
        });
        if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
        this.applyNotifications((await res.json()).settings);
        this.nstate = 'saved';
        setTimeout(() => { if (this.nstate === 'saved') this.nstate = ''; }, 3000);
        this.ntest = null;
        this.loadIssues(true, true);
      } catch (e) {
        this.nsaveError = e.message;
        this.nstate = 'failed';
      } finally {
        this.nsaving = false;
      }
    },

    // The test sends what is on the page, so a server can be tried before it is
    // saved. A secret left empty is the saved one; the server decides if that is allowed.
    async testNotifications() {
      if (this.ntesting || !this.nform) return;
      this.ntesting = true;
      this.ntest = null;
      const f = this.nform;
      try {
        const res = await api('/api/notifications/test', {
          method: 'POST',
          headers: { 'X-Soulseerr': '1', 'Content-Type': 'application/json' },
          body: JSON.stringify({
            url: f.url.trim(), topic: f.topic.trim(), auth: f.auth, username: f.username.trim(),
            password: f.password, token: f.token, priority: Number(f.priority), tags: f.tags.trim(),
          }),
        });
        if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
        this.ntest = await res.json();
      } catch (e) {
        this.ntest = { ok: false, message: e.message };
      } finally {
        this.ntesting = false;
      }
    },

    // ---- Account ----

    async loadAccount() {
      this.acctError = '';
      try {
        const res = await api('/api/me/notifications', { cache: 'no-store' });
        if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
        this.applyAccount(await res.json());
      } catch (e) {
        this.acctError = e.message;
      }
    },

    applyAccount(v) {
      this.acct = v;
      this.aform = { topic: v.topic, types: (v.types || []).slice() };
    },

    adirty() {
      return !!this.acct && (this.aform.topic.trim() !== this.acct.topic || !this.sameSet(this.aform.types, this.acct.types));
    },

    abar() {
      if (this.astate === 'failed') return { cls: 'failed', msg: this.asaveError };
      if (this.asaving) return { cls: 'dirty', msg: 'Saving…' };
      if (this.astate === 'saved') return { cls: 'saved', msg: 'Saved' };
      if (this.adirty()) return { cls: 'dirty', msg: 'You have unsaved changes' };
      return { cls: '', msg: '' };
    },

    adiscard() {
      if (this.acct) this.applyAccount(this.acct);
      this.astate = '';
      this.asaveError = '';
    },

    async saveAccount() {
      if (this.asaving || !this.adirty()) return;
      this.asaving = true;
      this.astate = '';
      try {
        const res = await api('/api/me/notifications', {
          method: 'POST',
          headers: { 'X-Soulseerr': '1', 'Content-Type': 'application/json' },
          body: JSON.stringify({ topic: this.aform.topic.trim(), types: this.aform.types }),
        });
        if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
        this.applyAccount(await res.json());
        this.atest = null;
        this.astate = 'saved';
        setTimeout(() => { if (this.astate === 'saved') this.astate = ''; }, 3000);
      } catch (e) {
        this.asaveError = e.message;
        this.astate = 'failed';
      } finally {
        this.asaving = false;
      }
    },

    // Sends to the saved topic, so unsaved edits are saved first by the person.
    async testAccount() {
      if (this.atesting) return;
      this.atesting = true;
      this.atest = null;
      try {
        const res = await api('/api/me/notifications/test', { method: 'POST', headers: { 'X-Soulseerr': '1', 'Content-Type': 'application/json' }, body: '{}' });
        if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
        this.atest = await res.json();
      } catch (e) {
        this.atest = { ok: false, message: e.message };
      } finally {
        this.atesting = false;
      }
    },

    setTheme(mode) {
      this.theme = mode;
      try {
        if (mode === 'auto') localStorage.removeItem(THEME_KEY);
        else localStorage.setItem(THEME_KEY, mode);
      } catch (e) {
        /* a browser that refuses storage still changes the theme, for this visit */
      }
      applyTheme(mode);
    },

    cycleTheme() {
      this.setTheme({ auto: 'light', light: 'dark', dark: 'auto' }[this.theme]);
    },

    themeLabel() {
      return { auto: 'Auto (follows your device)', light: 'Light', dark: 'Dark' }[this.theme];
    },

    mounted() {
      applyTheme(this.theme);
      matchMedia('(prefers-color-scheme: light)').addEventListener('change', () => {
        if (this.theme === 'auto') applyTheme('auto');
      });
      // What is downloading moves on its own, so the lists that show it refresh
      // while they are in view.
      setInterval(() => {
        if (document.hidden || !this.me) return;
        if (this.page === 'requests') this.loadRequests();
      }, 15000);
      window.addEventListener('click', (e) => {
        if (this.menuOpen && !e.target.closest('.menu-wrap')) this.menuOpen = false;
        if (this.swiped !== null && !e.target.closest('.swipe-action')) this.swiped = null;
      });
      window.addEventListener('keydown', (e) => { if (e.key === 'Escape') this.menuOpen = false; });
      api('/api/me', { cache: 'no-store' }).then((r) => r.ok && r.json()).then((m) => {
        if (!m) return;
        this.me = m;
        this.enter();
        if (this.canApprove()) this.refreshPendingCount();
        if (this.me.role === 'admin') this.loadIssues(false, true);
      }).catch(() => {});
      const q = new URLSearchParams(location.search).get('q');
      if (q) {
        this.query = q;
        this.search();
      }
      window.addEventListener('keydown', (e) => {
        if (e.key !== 'Escape') return;
        if (this.reqDialog) this.closeRequest(); // the dialog first, the album page after
        else if (this.selected) this.close();
      });
      window.addEventListener('popstate', () => this.syncFromHash());
      this.syncFromHash();
    },

    onInput() {
      clearTimeout(timer);
      timer = setTimeout(() => this.search(), DEBOUNCE_MS);
    },

    async search() {
      clearTimeout(timer);
      const q = this.query.trim();
      const mine = ++seq;

      this.loadingMore = false;
      this.moreError = '';

      // A pasted link is a playlist to request, not words to search for.
      this.linkMode = !!(this.me && this.me.playlists_enabled && LINK.test(q));
      if (this.linkMode) {
        this.artistHits = [];
        this.artistHitsLoading = false;
        this.albums = [];
        this.hasMore = false;
        this.searched = false;
        this.loading = false;
        this.error = '';
        this.replaceQuery('');
        await this.previewPlaylist(q, mine);
        return;
      }
      this.pl = null;
      this.plError = '';

      if (q.length < MIN_QUERY) {
        this.artistHits = [];
        this.artistHitsLoading = false;
        this.albums = [];
        this.hasMore = false;
        this.searched = false;
        this.loading = false;
        this.error = '';
        this.replaceQuery('');
        return;
      }

      // Nothing from the last search stays on screen: it would be someone else's results.
      this.albums = [];
      this.hasMore = false;
      this.artistHits = [];
      this.artistHitsLoading = true;
      this.loading = true;
      this.error = '';
      this.replaceQuery('?q=' + encodeURIComponent(q));
      this.searchArtists(q, mine); // alongside the albums; a failure only costs the artist row
      try {
        const res = await api('/api/search?q=' + encodeURIComponent(q));
        if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
        const data = await res.json();
        if (mine !== seq) return; // a newer search has superseded this one
        this.albums = data.albums;
        this.libraryOk = data.libraryOk;
        this.hasMore = data.hasMore;
        this.nextOffset = data.offset + data.albums.length;
        this.shownQuery = data.query;
        this.searched = true;
        if (data.libraryOk) this.loadOwned(data.albums);
      } catch (e) {
        if (mine !== seq) return;
        this.albums = [];
        this.hasMore = false;
        this.searched = false;
        this.error = e.message;
      } finally {
        if (mine === seq) this.loading = false;
      }
    },

    async searchArtists(q, mine) {
      this.artistHitsLoading = true;
      try {
        const res = await api('/api/artists?q=' + encodeURIComponent(q));
        if (!res.ok) throw new Error(res.statusText);
        const data = await res.json();
        if (mine === seq) this.artistHits = data.artists || [];
      } catch (e) {
        if (mine === seq) this.artistHits = [];
      } finally {
        if (mine === seq) this.artistHitsLoading = false;
      }
    },

    // --- an artist's page ---

    openArtist(hit) {
      history.pushState({ artist: hit.id }, '', location.pathname + location.search + '#artist=' + hit.id);
      this.showArtist(hit.id, hit.name, hit.disambiguation);
    },

    async showArtist(id, name, disambiguation) {
      const mine = ++artistSeq;
      this.artist = { id, name: name || '', disambiguation: disambiguation || '', albums: [], libraryOk: true };
      this.artistError = '';
      this.artistLoading = true;
      window.scrollTo(0, 0);
      try {
        const res = await api('/api/artist/' + id, { cache: 'no-store' });
        if (!res.ok) throw new Error(res.status === 404 ? 'That artist could not be found.' : (await res.text()).trim() || res.statusText);
        const data = await res.json();
        if (mine !== artistSeq) return;
        this.artist = data;
        this.artistGroup = ['albums', 'eps', 'singles', 'more'].find((g) => data.albums.some((a) => a.group === g)) || 'albums';
        if (data.libraryOk) this.loadOwned(this.gridAlbums()); // the tab on screen; another tab asks when opened
      } catch (e) {
        if (mine === artistSeq) this.artistError = e.message;
      } finally {
        if (mine === artistSeq) this.artistLoading = false;
      }
    },

    // leaveArtist goes back to the search the artist was opened from. Opened by a
    // pasted link there is nothing to go back to, so the address is rewritten.
    leaveArtist(fromTab) {
      artistSeq++;
      if (!fromTab && history.state && history.state.artist) {
        history.back();
        return;
      }
      this.artist = null;
      history.replaceState(null, '', location.pathname + location.search);
    },

    artistGroups() {
      if (!this.artist) return [];
      const names = { albums: 'Albums', eps: 'EPs', singles: 'Singles', more: 'More' };
      return Object.keys(names)
        .map((g) => ({ id: g, label: names[g], n: this.artist.albums.filter((a) => a.group === g).length }))
        .filter((g) => g.n);
    },

    // gridAlbums is what the poster grid shows: the search results, or one group of
    // the open artist's albums.
    gridAlbums() {
      return this.artist ? this.artist.albums.filter((a) => a.group === this.artistGroup) : this.albums;
    },

    // loadMore appends the next page of the search that is on screen. A new
    // search in the meantime wins: its sequence number differs, so this
    // page's answer is dropped.
    async loadMore() {
      if (this.loadingMore || !this.hasMore) return;
      const mine = seq;
      this.loadingMore = true;
      this.moreError = '';
      try {
        const res = await api('/api/search?q=' + encodeURIComponent(this.shownQuery) + '&offset=' + this.nextOffset);
        if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
        const data = await res.json();
        if (mine !== seq) return;
        // MusicBrainz can shift between pages; never show an album twice.
        const seen = new Set(this.albums.map((a) => a.id));
        const added = data.albums.filter((a) => !seen.has(a.id));
        this.albums = this.albums.concat(added);
        this.libraryOk = this.libraryOk && data.libraryOk;
        if (this.libraryOk) this.loadOwned(added);
        this.hasMore = data.hasMore;
        this.nextOffset = data.offset + data.albums.length;
      } catch (e) {
        if (mine === seq) this.moreError = e.message;
      } finally {
        if (mine === seq) this.loadingMore = false;
      }
    },

    clear() {
      this.query = '';
      this.search();
    },

    // --- a pasted playlist link ---

    // previewPlaylist reads the link the way SoulSync does, then has SoulSync read the
    // playlist, so the person sees what they are asking for. Only playlists: albums are
    // found by searching.
    async previewPlaylist(q, mine) {
      this.pl = null;
      this.plAll = false;
      this.plLink = null;
      this.plError = '';
      this.plNote = '';
      this.plRequestError = '';
      const d = SoulSyncURLDetect.detectPlaylistUrl(q);
      if (!SoulSyncURLDetect.isDetected(d)) {
        this.plError = d.error;
        return;
      }
      if (d.kind && d.kind !== 'playlist') {
        this.plError = 'That is ' + (d.kind === 'album' ? 'an album' : 'a song') + ', not a playlist. Search for the album by name instead.';
        return;
      }
      this.plLink = { source: d.source, url: d.url, id: d.id || '' };
      this.plLoading = true;
      try {
        const pl = await this.send('/api/playlist/preview', this.plLink);
        if (mine !== seq) return;
        this.pl = pl;
      } catch (e) {
        if (mine !== seq) return;
        this.plError = e.message;
      } finally {
        if (mine === seq) this.plLoading = false;
      }
    },

    async requestPlaylist() {
      if (this.plRequesting || !this.pl || !this.plLink) return;
      const mine = seq;
      this.plRequesting = true;
      this.plNote = '';
      this.plRequestError = '';
      try {
        const out = await this.send('/api/playlist/request', this.plLink);
        if (mine !== seq) return;
        this.plNote = {
          added: 'Requested. It is on its way to the library.',
          pending: 'Requested. An approver will look at it first.',
          added_unsearched: 'Requested, but it could not be started right now. It will be picked up later.',
        }[out.result] || 'Requested.';
        if (out.result === 'pending') this.pl = Object.assign({}, this.pl, { request: out.request });
        else this.pl = Object.assign({}, this.pl, { request: null, requested: true });
        if (this.canApprove()) this.refreshPendingCount();
      } catch (e) {
        if (mine === seq) this.plRequestError = e.message;
      } finally {
        this.plRequesting = false;
      }
    },

    sourceLabel(source) {
      return SoulSyncURLDetect.DETECTED_SOURCE_SERVICE_LABELS[source] || source;
    },

    // plTracks is the part of the playlist's track list the preview shows.
    plTracks() {
      const tracks = this.pl?.tracks || [];
      return this.plAll ? tracks : tracks.slice(0, PLAYLIST_FIRST);
    },

    plHidden() {
      return (this.pl?.tracks?.length || 0) - this.plTracks().length;
    },

    // replaceQuery keeps the search in the URL without touching an open album's hash.
    replaceQuery(search) {
      history.replaceState(history.state, '', location.pathname + search + location.hash);
    },

    // --- album page ---

    // restoreScroll puts the page back where it was before the album was opened.
    restoreScroll() {
      const y = this.albumScroll;
      PetiteVue.nextTick(() => window.scrollTo(0, y));
    },

    open(card) {
      // Where Back goes goes into the address, so a reload or a pasted link keeps it:
      // #album=<id>&artist=<id> from an artist's page, #album=<id>&from=requests from Requests.
      let ctx = { from: 'search', artist: '' };
      let hash = '#album=' + card.id;
      if (this.artist && this.page === 'search') {
        ctx = { from: 'artist', artist: this.artist.id };
        hash += '&artist=' + this.artist.id;
      } else if (this.page === 'requests') {
        ctx = { from: 'requests', artist: '' };
        hash += '&from=requests';
      }
      this.albumCtx = ctx;
      this.albumScroll = window.scrollY;
      history.pushState({ album: card.id }, '', location.pathname + location.search + hash);
      this.show(card);
    },

    // backLabel is what the album page's back link says.
    backLabel() {
      if (this.albumCtx.from === 'artist') return (this.artist && this.artist.name) || 'Artist';
      return this.albumCtx.from === 'requests' ? 'Requests' : 'Search';
    },

    // albumHash reads where an album's address says it was opened from. Anything that is
    // not a valid ID or a known origin is ignored: the page is then just an album.
    albumHash(hash) {
      const q = new URLSearchParams(hash.replace(/^#/, ''));
      const id = q.get('album');
      if (!id || !UUID.test(id)) return null;
      const artist = q.get('artist');
      if (artist && UUID.test(artist)) return { id, ctx: { from: 'artist', artist } };
      if (q.get('from') === 'requests') return { id, ctx: { from: 'requests', artist: '' } };
      return { id, ctx: { from: 'search', artist: '' } };
    },

    async show(card) {
      // Switching straight from one album to another (history navigation):
      // close the open sheet first, so nothing re-evaluates against a half
      // reset state.
      if (this.selected) {
        this.selected = null;
        await PetiteVue.nextTick();
      }
      this.detail = null;
      this.detailError = '';
      this.requestNote = '';
      this.requestError = '';
      this.requesting = false;
      this.reqDialog = false;
      this.picked = {};
      this.detailLoading = true;
      this.coverLoaded = false;
      this.selected = card;
      window.scrollTo(0, 0);
      this.loadDetail(card.id);
    },

    async loadDetail(id) {
      const mine = ++detailSeq;
      try {
        const res = await api('/api/album/' + id);
        if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
        const d = await res.json();
        if (mine === detailSeq) this.detail = d;
        // Keep the card behind the sheet in step with what SoulSync just said.
        const card = this.albums.find((a) => a.id === id) || (this.artist && this.artist.albums.find((a) => a.id === id));
        if (card && d.libraryOk) card.status = d.status;
        if (d.libraryOk && d.library) {
          this.owned = Object.assign({}, this.owned, {
            [id]: { have: d.library.tracksHave, total: d.library.tracksTotal, complete: d.status === 'available' },
          });
        }
      } catch (e) {
        if (mine === detailSeq) this.detailError = e.message;
      } finally {
        if (mine === detailSeq) this.detailLoading = false;
      }
    },

    // --- the request dialog: what of the open album to ask for ---
    //
    // As Seerr does for a series' seasons: Request opens a list of the tracks, none
    // ticked. Every missing one is a request for the album; fewer is a request for
    // those tracks. Either way they go onto the asker's SoulSync
    // wishlist once an approver says yes (at once for an approver's own).

    // pickable: a track that can be asked for: not in the library, and with a
    // recording ID to name it by.
    pickable(t) {
      return !!t.recording && t.hasFile !== true;
    },

    // sheetPickable: a missing track on the album page can be ticked straight in
    // the list (the Request button then sends what is ticked) while the album can
    // be requested by this person and nothing has just been sent.
    sheetPickable(t) {
      return !!this.detail && this.detail.canRequest && this.mayRequest() && !this.requestNote && !this.requesting && this.pickable(t);
    },

    missingTracks() {
      return this.tracks().filter((t) => this.pickable(t));
    },

    openRequestDialog() {
      if (!this.detail || !this.detail.canRequest) return;
      this.picked = {}; // nothing ticked: what to ask for is the asker's choice
      this.requestError = '';
      this.reqDialog = true;
    },

    closeRequest() {
      if (this.requesting) return;
      this.reqDialog = false;
      this.requestError = '';
    },

    togglePick(t) {
      if (!this.pickable(t)) return;
      this.picked = Object.assign({}, this.picked, { [t.recording]: !this.picked[t.recording] });
    },

    pickCount() {
      return Object.values(this.picked).filter(Boolean).length;
    },

    allMissingPicked() {
      const m = this.missingTracks();
      return m.length > 0 && m.every((t) => this.picked[t.recording]);
    },

    pickAll(on) {
      const picked = {};
      if (on) this.missingTracks().forEach((t) => { picked[t.recording] = true; });
      this.picked = picked;
    },

    discMissing(g) {
      return g.tracks.filter((t) => this.pickable(t));
    },

    // discPicked: 'all', 'some' or 'none' of a disc's missing tracks are ticked.
    discPicked(g) {
      const m = this.discMissing(g);
      const n = m.filter((t) => this.picked[t.recording]).length;
      return n === 0 ? 'none' : n === m.length ? 'all' : 'some';
    },

    pickDisc(g, on) {
      const picked = Object.assign({}, this.picked);
      this.discMissing(g).forEach((t) => { picked[t.recording] = on; });
      this.picked = picked;
    },

    requestLabel() {
      if (this.requesting) return 'Requesting…';
      const n = this.pickCount();
      if (!n) return 'Request';
      if (this.allMissingPicked()) return 'Request album';
      return 'Request ' + n + (n === 1 ? ' track' : ' tracks');
    },

    // confirmRequest sends what is ticked. Every missing track is the album (one
    // pending request per album, and SoulSync skips what it already has); fewer is
    // those tracks. The header proves the call came from this page.
    async confirmRequest() {
      if (this.requesting || !this.selected || !this.pickCount()) return;
      const id = this.selected.id;
      const whole = this.allMissingPicked();
      const recordings = Object.keys(this.picked).filter((k) => this.picked[k]);
      this.requesting = true;
      this.requestError = '';
      this.requestNote = '';
      try {
        const data = whole
          ? await this.send('/api/album/' + id + '/request', {})
          : await this.send('/api/album/' + id + '/tracks/request', { recordings });
        if (!this.selected || this.selected.id !== id) return;
        const what = whole ? 'The album is' : recordings.length === 1 ? 'The track is' : 'The ' + recordings.length + ' tracks are';
        this.requestNote = {
          added: what + ' on your wishlist in SoulSync and being looked for.',
          pending: 'Requested. An approver will look at it first.',
          added_unsearched: what + ' on your wishlist in SoulSync. The search starts with its next run.',
          exists: 'This album is already in the library.',
        }[data.result] || 'Requested.';
        this.reqDialog = false;
        this.picked = {};
        await this.loadDetail(id);
      } catch (e) {
        if (this.selected && this.selected.id === id) this.requestError = e.message;
      } finally {
        this.requesting = false;
      }
    },

    close() {
      if (!this.selected) return;
      detailSeq++;
      // `detail` is deliberately left as is: nulling it makes petite-vue
      // re-evaluate the sheet's expressions before it removes the sheet. It is
      // reset when the next album opens, while the sheet is not rendered.
      this.selected = null;
      this.restoreScroll();
      // Back to the search URL; if the sheet was opened from a pasted link
      // there is no history entry to pop, so rewrite it instead.
      if (history.state && history.state.album) {
        history.back();
        return;
      }
      // Opened by a reload or a pasted link: there is no earlier page to go back to, so go to
      // the place the address names.
      const c = this.albumCtx;
      const target = c.from === 'artist' ? '#artist=' + c.artist : c.from === 'requests' ? '#/requests' : '';
      history.replaceState(null, '', location.pathname + location.search + target);
    },

    syncFromHash() {
      // Links in old notifications point at the approvals page: that is Requests, pending.
      if (location.hash === '#/approvals') {
        this.filter = 'pending';
        history.replaceState(null, '', location.pathname + '#/requests');
      }
      const page = PAGE_OF_HASH[location.hash];
      if (page === 'settings') this.settingsTab = TAB_OF_HASH[location.hash] || 'soulsync';
      if (page) {
        if (this.selected) {
          detailSeq++;
          this.selected = null;
          this.restoreScroll();
        }
        if (page !== this.page) this.showPage(page);
        return;
      }
      // An artist's hash shows their page in Search; an album's hash opens its sheet
      // over whatever is showing, so the artist's page stays behind it.
      const am = /^#artist=(.+)$/.exec(location.hash);
      if (am && UUID.test(am[1])) {
        if (this.selected) {
          detailSeq++;
          this.selected = null;
          this.restoreScroll();
        }
        if (this.page !== 'search') this.showPage('search');
        if (!this.artist || this.artist.id !== am[1]) this.showArtist(am[1]);
        return;
      }
      if (!/^#album=/.test(location.hash)) this.artist = null;
      // An album's address says where it was opened from, and the page behind it is that
      // place (so Back returns there); anything else is search.
      if (!/^#album=/.test(location.hash) && this.page !== 'search') this.showPage('search');
      const alb = this.albumHash(location.hash);
      if (alb) {
        this.albumCtx = alb.ctx;
        if (alb.ctx.from === 'artist') {
          if (this.page !== 'search') this.showPage('search');
          if (!this.artist || this.artist.id !== alb.ctx.artist) this.showArtist(alb.ctx.artist);
        } else if (alb.ctx.from === 'requests') {
          this.artist = null;
          if (this.page !== 'requests') this.showPage('requests');
        } else {
          this.artist = null; // an album opened from search results has no artist page behind it
          if (this.page !== 'search') this.showPage('search');
        }
        if (!this.selected || this.selected.id !== alb.id) {
          this.show(this.albums.find((a) => a.id === alb.id) || { id: alb.id, secondaryTypes: [], cover: '/api/cover/' + alb.id });
        }
      } else if (this.selected) {
        detailSeq++;
        this.selected = null;
        this.restoreScroll();
      }
    },

    // view merges what the search result already told us with the fuller
    // detail, so the sheet has a title the moment it opens and still works
    // when the metadata service is down.
    view() {
      const s = this.selected || {};
      const d = this.detail && this.detail.metadataOk ? this.detail : {};
      return {
        id: s.id,
        artistId: d.artistId || s.artistId || '',
        title: d.title || s.title || '',
        artist: d.artist || s.artist || '',
        type: d.type || s.type || '',
        secondaryTypes: d.secondaryTypes || s.secondaryTypes || [],
        year: d.year || s.year || 0,
        status: this.detail ? this.detail.status : s.status || '',
      };
    },

    // coverSrc is empty (no request) while no album is open, so the sheet's
    // image never asks for /api/cover/undefined as the sheet is torn down.
    // thumbSrc is the small cover the lists already loaded (so it comes from the
    // browser's cache); it shows under the larger one until that has arrived.
    thumbSrc() {
      return this.selected ? '/api/cover/' + this.selected.id : '';
    },
    coverSrc() {
      return this.selected ? '/api/cover/' + this.selected.id + '?size=500' : '';
    },

    tracks() {
      return this.detail ? this.detail.trackList.tracks : [];
    },

    // discs groups the track list by disc, for multi-disc albums.
    discs() {
      const out = [];
      for (const t of this.tracks()) {
        let g = out.find((x) => x.disc === t.disc);
        if (!g) out.push((g = { disc: t.disc, tracks: [] }));
        g.tracks.push(t);
      }
      return out;
    },

    trackNote() {
      const d = this.detail;
      if (!d) return '';
      const tl = d.trackList;
      if (tl.source === 'library' && d.library) {
        return `From your library: ${d.library.tracksHave} of ${d.library.tracksTotal} tracks on disk`;
      }
      if (tl.source === 'edition' && tl.edition) {
        const e = tl.edition;
        const bits = [e.date, e.format, e.country].filter(Boolean).join(' · ');
        return `Edition: ${bits || 'unknown'} · ${e.trackCount} tracks, the most common of ${e.editionsTotal} editions`;
      }
      return '';
    },

    // --- requests ---

    // send POSTs JSON the way the server's write guard wants, and throws the
    // server's own words (with .status) on a failure.
    async send(url, body) {
      const res = await api(url, {
        method: 'POST',
        headers: { 'X-Soulseerr': '1', 'Content-Type': 'application/json' },
        body: body === undefined ? undefined : JSON.stringify(body),
      });
      if (!res.ok) {
        const err = new Error((await res.text()).trim() || res.statusText);
        err.status = res.status;
        throw err;
      }
      return res.json();
    },

    async fetchRequests(scope) {
      const res = await api('/api/requests?scope=' + scope, { cache: 'no-store' });
      if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
      return (await res.json()).requests;
    },

    // loadRequests fetches what this person may see: their own; with approving
    // rights also what waits on them; an admin sees everyone's.
    async loadRequests() {
      this.reqsError = '';
      try {
        let list;
        if (this.me.role === 'admin') list = await this.fetchRequests('all');
        else if (this.canApprove()) {
          const [mine, waiting] = await Promise.all([this.fetchRequests('mine'), this.fetchRequests('pending')]);
          const seen = new Set(mine.map((r) => r.id));
          list = mine.concat(waiting.filter((r) => !seen.has(r.id)));
        } else list = await this.fetchRequests('mine');
        this.reqs = list;
        if (this.canApprove()) this.pendingCount = list.filter((r) => r.state === 'pending').length;
        this.reqsLoaded = true;
      } catch (e) {
        this.reqsError = e.message;
      }
    },

    async refreshPendingCount() {
      try {
        this.pendingCount = (await this.fetchRequests('pending')).length;
      } catch (e) {
        /* the badge is a convenience; the page reports real errors */
      }
    },

    // kind puts a request in one of the filters, each in exactly one. What happens
    // after approval is SoulSync's to show: approved means it is in SoulSync, failed
    // that SoulSync was busy and starts on it with its next run.
    kind(r) {
      if (r.state !== 'approved') return r.state;
      return r.result === 'added_unsearched' ? 'failed' : 'approved';
    },

    // shown is the list as filtered and sorted. Last modified is when it was last
    // decided, or asked if it has not been.
    shown() {
      const when = (r) => Date.parse(this.sort === 'modified' && r.decidedAt ? r.decidedAt : r.createdAt) || 0;
      return this.reqs
        .filter((r) => this.filter === 'all' || this.kind(r) === this.filter)
        .sort((a, b) => when(b) - when(a) || b.id - a.id);
    },

    pick(group, value) {
      this[group] = value;
      this.menuOpen = false;
    },

    filterLabel() {
      return { all: 'All', pending: 'Pending', approved: 'Approved', failed: 'Starting later', declined: 'Declined' }[this.filter];
    },

    // openRequest opens the album's sheet over the current page.
    openRequest(r) {
      // A tap on a row that is slid open (or just swiped) closes it instead of opening.
      if (this.swiped !== null || Date.now() - this.swipedAt < 400) {
        this.swiped = null;
        return;
      }
      if (r.kind === 'playlist') return; // a playlist has no page here; SoulSync has it
      const id = this.reqAlbum(r);
      this.open({ id, title: r.title, artist: r.artist, secondaryTypes: [], cover: '/api/cover/' + id });
    },

    // reqAlbum is the album a request is about: for some tracks, the album they are from.
    reqAlbum(r) {
      return r.kind === 'tracks' && r.wish ? r.wish.albumId : r.albumId;
    },

    // reqSubject names a request: the album or playlist, the one track, or "3 tracks from …".
    reqSubject(r) {
      if (r.kind !== 'tracks' || !r.wish) return r.title;
      if (r.wish.tracks.length === 1) return r.wish.tracks[0].title;
      return r.wish.tracks.length + ' tracks from ' + r.title;
    },

    // --- swipe a row to reveal Delete, as on iOS (touch only) ---

    swipeStart(e, r) {
      if (e.pointerType !== 'touch' || !this.canDelete(r)) return;
      this.drag = { id: r.id, x0: e.clientX, y0: e.clientY, dx: 0, active: false, base: this.swiped === r.id ? -SWIPE_W : 0 };
    },

    swipeMove(e, r) {
      const d = this.drag;
      if (!d || d.id !== r.id) return;
      const dx = e.clientX - d.x0;
      const dy = e.clientY - d.y0;
      if (!d.active) {
        if (Math.abs(dx) > 10 && Math.abs(dx) > Math.abs(dy) * 1.5) d.active = true; // sideways: ours
        else if (Math.abs(dy) > 10) this.drag = null; // downwards: a scroll
        if (!d.active) return;
        if (this.swiped !== null && this.swiped !== r.id) this.swiped = null; // one open row at a time
      }
      d.dx = dx;
    },

    swipeEnd(e, r) {
      const d = this.drag;
      this.drag = null;
      if (!d || !d.active) return;
      this.swipedAt = Date.now(); // the click that follows a swipe must not open the album
      this.swiped = this.shift(d) < -SWIPE_W / 2 ? r.id : null;
    },

    shift(d) {
      return Math.min(0, Math.max(-SWIPE_W, d.base + d.dx));
    },

    // rowShift is how far the row is slid left: with the finger while dragging,
    // else all the way open or shut.
    rowShift(r) {
      const d = this.drag;
      if (d && d.active && d.id === r.id) return this.shift(d);
      return this.swiped === r.id ? -SWIPE_W : 0;
    },

    // removeNow is the revealed Delete button: the swipe was the deliberate step.
    removeNow(r) {
      this.deleting = r.id;
      this.remove(r);
    },

    // canDelete mirrors the server: an admin may delete any request, anyone else only
    // their own that is still waiting. The server decides; this only hides the button.
    canDelete(r) {
      if (!this.me) return false;
      return this.me.role === 'admin' || (r.state === 'pending' && r.requester.sub === this.me.sub);
    },

    // remove asks twice, since a record cannot be brought back: the first press
    // turns the button into the question. Only the record goes; SoulSync is untouched.
    async remove(r) {
      if (this.busy[r.id]) return;
      if (this.deleting !== r.id) {
        this.deleting = r.id;
        return;
      }
      this.busy[r.id] = true;
      this.rowError[r.id] = '';
      this.notice = '';
      try {
        const res = await api('/api/requests/' + r.id, { method: 'DELETE', headers: { 'X-Soulseerr': '1' } });
        if (!res.ok && res.status !== 404) throw new Error((await res.text()).trim() || res.statusText);
        this.deleting = null;
        await this.loadRequests();
      } catch (e) {
        this.rowError[r.id] = e.message;
      } finally {
        this.busy[r.id] = false;
      }
    },

    startDecline(r) {
      this.declining = r.id;
      this.declineReason = '';
      this.rowError[r.id] = '';
    },

    cancelDecline() {
      this.declining = null;
    },

    // approve asks the server to approve: that is what hands the request to SoulSync,
    // so it is a real action and says what it did. fromSheet
    // refreshes the open sheet instead of the queue.
    async approve(r, fromSheet) {
      if (this.busy[r.id]) return;
      this.busy[r.id] = true;
      this.rowError[r.id] = '';
      this.notice = '';
      try {
        const out = await this.send('/api/requests/' + r.id + '/approve');
        this.notice = out.result === 'added_unsearched'
          ? 'Approved ' + r.title + '. SoulSync was busy, so it starts with its next run.'
          : 'Approved ' + r.title + '.';
        await this.afterDecision(r, fromSheet);
      } catch (e) {
        this.rowError[r.id] = e.status === 409 ? 'Someone else has already decided this.' : e.message;
        if (e.status === 409) await this.afterDecision(r, fromSheet);
      } finally {
        this.busy[r.id] = false;
      }
    },

    async decline(r, fromSheet) {
      if (this.busy[r.id]) return;
      this.busy[r.id] = true;
      this.rowError[r.id] = '';
      this.notice = '';
      try {
        await this.send('/api/requests/' + r.id + '/decline', { reason: this.declineReason.trim() });
        this.notice = 'Declined ' + r.title + '.';
        this.declining = null;
        await this.afterDecision(r, fromSheet);
      } catch (e) {
        this.rowError[r.id] = e.status === 409 ? 'Someone else has already decided this.' : e.message;
        if (e.status === 409) await this.afterDecision(r, fromSheet);
      } finally {
        this.busy[r.id] = false;
      }
    },

    // afterDecision brings the screen up to date: the sheet if it was decided there,
    // and always the page behind it, which would otherwise keep showing the request.
    async afterDecision(r, fromSheet) {
      if (fromSheet && this.pl && this.pl.request && this.pl.request.id === r.id) {
        this.pl = Object.assign({}, this.pl, { request: null, requested: true });
      }
      if (fromSheet && this.selected && this.selected.id === r.albumId) await this.loadDetail(r.albumId);
      if (this.page === 'requests') await this.loadRequests();
      else this.refreshPendingCount();
    },

    // reqStateLabel is the request's own state. Once approved it is in SoulSync,
    // whose own pages show how the download goes.
    reqStateLabel(r) {
      return { pending: 'Waiting for approval', approved: 'Approved', declined: 'Declined' }[r.state] || r.state;
    },

    reqStateClass(r) {
      return r.state;
    },

    // --- issues ---

    // loadIssues asks the server what is wrong. fresh runs the checks again now
    // (they talk to SoulSync), otherwise a recent answer will do. quiet only updates
    // the count in the nav, for the page load and after a save.
    async loadIssues(fresh, quiet) {
      if (this.issuesChecking) return;
      if (!quiet) {
        this.issuesChecking = true;
        this.issuesError = '';
      }
      try {
        const res = await api('/api/issues' + (fresh ? '?fresh=1' : ''), { cache: 'no-store' });
        if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
        const data = await res.json();
        this.issueCount = data.count;
        if (!quiet) {
          this.issues = data.issues;
          this.issuesLoaded = true;
        }
      } catch (e) {
        if (!quiet) this.issuesError = e.message;
      } finally {
        if (!quiet) this.issuesChecking = false;
      }
    },

    // --- settings: users ---

    async loadUsers() {
      this.usersError = '';
      try {
        const res = await api('/api/users', { cache: 'no-store' });
        if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
        this.users = (await res.json()).users;
        this.usersLoaded = true;
      } catch (e) {
        this.usersError = e.message;
      }
      this.loadSoulProfiles();
    },

    // loadSoulProfiles reads SoulSync's profiles, and which one each unlinked
    // person's name matches. Without SoulSync the column is simply not shown.
    async loadSoulProfiles() {
      try {
        const res = await api('/api/soulsync/profiles', { cache: 'no-store' });
        if (!res.ok) throw new Error((await res.text()).trim() || res.statusText);
        this.soulProfiles = await res.json();
      } catch (e) {
        this.soulProfiles = { enabled: false, profiles: [], matches: {} };
        this.usersError = 'Could not read the SoulSync profiles: ' + e.message;
      }
    },

    // soulProfileName is a profile's name by ID, for the "matched by name" option.
    soulProfileName(id) {
      const p = this.soulProfiles.profiles.find((x) => x.id === id);
      return p ? p.name : '#' + id;
    },

    // setSoulProfile links a person to a SoulSync profile at once, like the
    // approver checkbox; the empty choice unlinks them (matched by name again).
    async setSoulProfile(u, value) {
      if (this.userBusy[u.sub]) return;
      this.userBusy[u.sub] = true;
      this.usersError = '';
      try {
        const profile = value === '' ? null : Number(value);
        this.users = (await this.send('/api/users/soulsync-profile', { sub: u.sub, profile })).users;
        await this.loadSoulProfiles(); // the name matches change with the links
      } catch (e) {
        this.usersError = e.message;
        await this.loadUsers();
      } finally {
        this.userBusy[u.sub] = false;
      }
    },

    // setApprover saves at once: a checkbox that waits for a Save button invites
    // forgetting it, and the server answers with the whole list, so what is shown
    // is what was stored.
    async setApprover(u, approver) {
      if (this.userBusy[u.sub]) return;
      this.userBusy[u.sub] = true;
      this.usersError = '';
      try {
        this.users = (await this.send('/api/users/approver', { sub: u.sub, approver })).users;
      } catch (e) {
        this.usersError = e.message;
        await this.loadUsers(); // put the checkbox back to what is stored
      } finally {
        this.userBusy[u.sub] = false;
      }
    },

    // --- formatting ---

    // ago says how long ago an RFC 3339 time was, in the largest sensible unit.
    ago(iso) {
      const t = Date.parse(iso);
      if (!t) return '';
      const s = Math.max(0, Math.round((Date.now() - t) / 1000));
      if (s < 60) return 'just now';
      const units = [['day', 86400], ['hour', 3600], ['minute', 60]];
      for (const [name, n] of units) {
        if (s >= n) {
          const v = Math.floor(s / n);
          return v + ' ' + name + (v === 1 ? '' : 's') + ' ago';
        }
      }
      return '';
    },


    // shownStatus: whether a status has a chip at all.
    shownStatus(s) {
      return !!s && !!STATUS_LABELS[s];
    },

    // loadOwned asks, after the cards are on screen, how much of each album is in
    // the library: track by track, which a search alone cannot tell. Albums already
    // asked about are not asked again; at most 60 go in one question.
    async loadOwned(list) {
      const ids = list.map((a) => a.id).filter((id) => !(id in this.owned) && !ownedAsking.has(id));
      for (let i = 0; i < ids.length; i += 60) {
        const chunk = ids.slice(i, i + 60);
        chunk.forEach((id) => ownedAsking.add(id));
        try {
          const res = await api('/api/library/owned?ids=' + chunk.join(','), { cache: 'no-store' });
          if (!res.ok) throw new Error(res.statusText);
          const data = await res.json();
          if (!data.libraryOk) this.libraryOk = false;
          // An album with no answer (no details to read) is remembered as unknown,
          // so it is not asked about again and shows no chip.
          const next = Object.assign({}, this.owned);
          chunk.forEach((id) => { next[id] = data.albums[id] || null; });
          this.owned = next;
        } catch (e) {
          this.libraryOk = false;
        } finally {
          chunk.forEach((id) => ownedAsking.delete(id));
        }
      }
    },

    // ownedPending: the library has not answered for this card yet, so a skeleton
    // pill holds the chip's place. A library that cannot be asked shows none.
    ownedPending(a) {
      const lib = this.artist ? this.artist.libraryOk : this.libraryOk;
      return lib && this.libraryOk && !(a.id in this.owned);
    },

    // cardChip is what a card shows: waiting for approval first, then how much of
    // it is in the library: all of it, some ("4/12"), or nothing.
    cardChip(a) {
      if (a.status === 'pending') return { cls: 'pending', label: STATUS_LABELS.pending };
      const o = this.owned[a.id];
      if (!o) return null;
      if (o.complete) return { cls: 'available', label: STATUS_LABELS.available };
      if (o.have > 0 && o.total > 0) return { cls: 'partial', label: o.have + '/' + o.total };
      return null;
    },

    statusLabel(s) {
      return STATUS_LABELS[s] || s;
    },

    // kindClass maps an album type to its pill colour class (album, ep, ...).
    kindClass(a) {
      return (a.type || 'album').toLowerCase().replace(/[^a-z]/g, '');
    },

    // hueFor picks a stable hue per title for the cover fallback, the same
    // palette reaparr uses.
    hueFor(title) {
      const hues = [290, 150, 60, 200, 25, 330];
      let h = 0;
      for (const c of title || '') h = (h * 31 + c.charCodeAt(0)) >>> 0;
      return hues[h % hues.length];
    },

    fmtDuration(ms) {
      if (!ms) return '';
      const s = Math.round(ms / 1000);
      return Math.floor(s / 60) + ':' + String(s % 60).padStart(2, '0');
    },

    fmtSize(bytes) {
      if (!bytes) return '';
      const u = ['B', 'KB', 'MB', 'GB', 'TB'];
      let i = 0;
      let n = bytes;
      while (n >= 1024 && i < u.length - 1) {
        n /= 1024;
        i++;
      }
      return (i ? n.toFixed(n >= 100 ? 0 : 1) : n) + ' ' + u[i];
    },
  };
}

PetiteVue.createApp({ App }).mount('#app');
