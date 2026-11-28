/*
 * SoulSync's playlist link detection, borrowed so albumarr reads a pasted link
 * exactly as SoulSync does and never disagrees with the parse that follows.
 *
 * From https://github.com/Nezreka/SoulSync at 32480b35a71186988b8c63cdcd52a342bebef561:
 *   webui/src/routes/sync/-sync.urls.ts        (the four extractors)
 *   webui/src/routes/sync/-sync.url-detect.ts  (detectPlaylistUrl, isDetected)
 * Only the TypeScript types are removed and the two files joined; the logic and the
 * messages are unchanged. Copy them again when SoulSync changes them.
 *
 * Copyright (c) [2025] [SoulSync]
 *
 * Permission is hereby granted, free of charge, to any person obtaining a copy
 * of this software and associated documentation files (the "Software"), to deal
 * in the Software without restriction, including without limitation the rights
 * to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
 * copies of the Software, and to permit persons to whom the Software is
 * furnished to do so, subject to the following conditions:
 *
 * The above copyright notice and this permission notice shall be included in all
 * copies or substantial portions of the Software.
 *
 * THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
 * IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
 * FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
 * AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
 * LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
 * OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
 * SOFTWARE.
 */
var SoulSyncURLDetect = (function () {
  'use strict';

  /* ── -sync.urls.ts ─────────────────────────────────────────────────────── */

  /**
   * Deezer playlist id from a URL or a bare numeric id (the regex at
   * sync-services.js 8783-8784, shared with the Deezer-link parse head).
   */
  function extractDeezerPlaylistId(url) {
    // The locale segment can carry a region (/en-us/), not just a language.
    const match = url.match(/deezer\.com\/(?:[a-z]{2}(?:-[a-z]{2})?\/)?playlist\/(\d+)/i);
    return match ? match[1] : /^\d+$/.test(url) ? url : null;
  }

  /**
   * A Deezer share link — what the Share button in Deezer's own apps copies.
   *
   * These carry no playlist id at all; it only exists after following a
   * redirect, which the browser cannot do cross-origin. So the id cannot be
   * extracted here, and the URL cannot be forwarded to the API either (it would
   * have to ride in a path segment, and it contains slashes).
   *
   * Recognising them is still worth it: telling someone their own app's share
   * link is "Invalid... Expected format: deezer.com/playlist/{id}" reads as the
   * feature being broken, when the fix is one step they have no way to guess.
   */
  function isDeezerShareUrl(url) {
    return /^(?:https?:\/\/)?(?:link\.deezer\.com\/|deezer\.page\.link\/)/i.test((url || '').trim());
  }

  /**
   * Spotify id + type from an open.spotify.com playlist/album URL (the regex at
   * sync-services.js 8789, shared with parseSpotifyPublicUrl).
   */
  function extractSpotifyPublicId(url) {
    const m = url.match(/open\.spotify\.com\/(playlist|album)\/([a-zA-Z0-9]+)/);
    return m ? { type: m[1], id: m[2] } : null;
  }

  /**
   * iTunes/Apple Music link id extraction (sync-services.js 8802-8820): 6 URI
   * schemes, the ?i= track param, /song and /album numeric path ids, and pl.*
   * playlist ids. Null for anything unrecognisable (including non-URLs).
   */
  function extractITunesLinkId(url) {
    try {
      const raw = (url || '').trim();
      const uriMatch = raw.match(/^(?:itunes|applemusic):(album|track|playlist):([A-Za-z0-9._-]+)$/i);
      if (uriMatch) return { type: uriMatch[1].toLowerCase(), id: uriMatch[2] };
      const parsed = new URL(raw);
      const trackId = parsed.searchParams.get('i');
      if (trackId && /^\d+$/.test(trackId)) return { type: 'track', id: trackId };
      const songMatch = parsed.pathname.match(/\/song(?:\/[^/]+)?\/(\d+)/);
      if (songMatch) return { type: 'track', id: songMatch[1] };
      const albumMatch = parsed.pathname.match(/\/album(?:\/[^/]+)?\/(\d+)/);
      if (albumMatch) return { type: 'album', id: albumMatch[1] };
      const playlistMatch = parsed.pathname.match(/\/playlist(?:\/[^/]+)?\/(pl\.[A-Za-z0-9._-]+)/);
      if (playlistMatch) return { type: 'playlist', id: playlistMatch[1] };
    } catch {
      return null;
    }
    return null;
  }

  /* ── -sync.url-detect.ts ───────────────────────────────────────────────── */

  const NOTHING_PASTED = 'Paste a playlist link to get started.';

  const UNRECOGNISED =
    'That link is not one we can read. Paste a playlist or album link from ' +
    'Spotify, Apple Music, Deezer or YouTube.';

  /**
   * A Deezer share link carries no id — it only exists behind a redirect the
   * browser cannot follow cross-origin. Naming the one step that fixes it beats
   * calling the user's own share button invalid.
   */
  const DEEZER_SHARE =
    'That is a Deezer share link, which hides the playlist id behind a redirect. ' +
    'Open it in a browser and paste the deezer.com/playlist/… address it lands on.';

  function detectPlaylistUrl(raw) {
    const url = (raw || '').trim();
    if (!url) return { source: null, error: NOTHING_PASTED };

    // Before the ordinary Deezer branch — a share link would otherwise fall all
    // the way through to "not recognised", which is the least useful thing we
    // could say about a link the user got from Deezer itself.
    if (isDeezerShareUrl(url)) return { source: null, error: DEEZER_SHARE };

    const spotify = extractSpotifyPublicId(url);
    if (spotify) {
      return { source: 'spotify_public', url, id: spotify.id, kind: spotify.type };
    }

    // Apple's extractor also accepts `itunes:`/`applemusic:` URI schemes, which
    // are not URLs at all and would confuse anything host-based.
    const itunes = extractITunesLinkId(url);
    if (itunes) {
      return { source: 'itunes_link', url, id: itunes.id, kind: itunes.type };
    }

    // A bare number satisfies extractDeezerPlaylistId, so require the host too:
    // `12345` is an unfinished paste, not a Deezer playlist.
    if (/deezer\.com/i.test(url)) {
      const id = extractDeezerPlaylistId(url);
      if (id) return { source: 'deezer', url, id };
      return {
        source: null,
        error: 'That Deezer link has no playlist id. It should look like deezer.com/playlist/12345.',
      };
    }

    if (/(?:music\.)?youtube\.com\/playlist/i.test(url)) {
      return { source: 'youtube', url };
    }

    // Recognisably YouTube, but not a playlist — worth saying so, because it is
    // the single most common near-miss (pasting a video instead of its playlist).
    if (/(?:music\.)?youtube\.com|youtu\.be/i.test(url)) {
      return {
        source: null,
        error: 'That is a YouTube link, but not a playlist one. Open the playlist and copy its URL.',
      };
    }

    return { source: null, error: UNRECOGNISED };
  }

  /** Narrowing helper, so call sites read as intent rather than as a null check. */
  function isDetected(d) {
    return d.source !== null;
  }

  /**
   * What each SERVICE is called — which is not the tab name. Saying "that is a
   * Deezer Link link" is the sentence you get from reusing one label for both.
   */
  const DETECTED_SOURCE_SERVICE_LABELS = {
    spotify_public: 'Spotify',
    itunes_link: 'Apple Music',
    deezer: 'Deezer',
    youtube: 'YouTube',
  };

  return { detectPlaylistUrl, isDetected, DETECTED_SOURCE_SERVICE_LABELS };
})();
