import type { SVGProps } from "react";

/* ===========================================================================
   THE PLATFORMS' OWN MARKS, IN THE PLATFORMS' OWN COLOURS.

   Chat rows used to be labelled with lucide approximations -- a gamepad for
   Twitch, a thumbs-up for Facebook, a monitor for YouTube, a lightning bolt
   for Kick. Every one of them is a guess at a brand, and three of the four
   read as something else entirely: the thumbs-up is a reaction, the gamepad is
   a games category, the bolt is a status. On a page whose entire claim is
   "every platform in one timeline", the icon that says WHICH platform is the
   load-bearing element, and it was the one thing being approximated.

   The marks were then drawn in currentColor and tinted with the theme's
   accent for each platform: a blue Twitch Glitch, a cyan Facebook "f", a
   theme-red YouTube icon. Every one of those owners forbids exactly that:
     - Twitch: "Don't modify or alter Twitch Brand Assets in any way, such as
       changing the color" (legal.twitch.com/en/legal/trademark).
     - YouTube: "You cannot modify the colors of the YouTube logos or YouTube
       Icons" (developers.google.com/youtube/terms/branding-guidelines), and
       that page is part of the YouTube API terms the chat reader runs under.
     - Facebook: the "f" is Facebook Blue with a white "f", or white on Facebook
       Blue (about.meta.com/brand/resources/facebook/logo).
   So the colours now live HERE, as fills on the paths, and a className on the
   <svg> sizes and spaces a mark but cannot repaint it. The platform's accent
   from lib/chat.ts still belongs to the row's rule and the filter chip; it is
   the mark alone that is no longer the kit's to colour.

   Twitch, Kick and X draw in --brand-mono: pure white on the dark theme, pure
   black on the light one. X presents its mark in one colour; Twitch's
   one-colour Glitch is in its brand kit (a download, not yet checked here);
   Kick publishes no guidelines at all. White or black is the least-altered
   form of each. YouTube and Facebook carry their brand colours on both
   themes: Meta's page allows only the blue "f" or a white one on blue, and
   no one-colour YouTube icon for this use was confirmed.

   NOT YET CHECKED AGAINST THE OWNERS' FILES: the two hex values below are the
   ones Simple Icons records. YouTube's brand page names its red only in words,
   and reports of Facebook's 2023 refresh disagree on the blue. Swapping in the
   official icon files from each brand kit would settle both.

   Paths are Simple Icons (https://simpleicons.org), CC0 1.0, copied verbatim
   from the published SVGs rather than redrawn; the YouTube triangle and the
   Facebook backing disc are the white parts those single-path icons leave as
   holes. The logos remain the trade marks of their respective owners and are
   used here only to identify the service each message came from.
   =========================================================================== */

/** A part of a mark: one path and the colour it is always drawn in. */
type Part = Readonly<{ d: string; fill: string }>;

/** Pure white on the dark theme, pure black on the light (index.css). */
const MONO = "var(--brand-mono)";
/** YouTube red, as Simple Icons records it (unconfirmed; see above). */
const YOUTUBE_RED = "#FF0000";
/** Facebook Blue, as Simple Icons records it (unconfirmed; see above). */
const FACEBOOK_BLUE = "#0866FF";
const WHITE = "#FFFFFF";

/** Every mark shares a viewBox and differs only in its parts -- so the wrapper
 *  is written once. A component per platform rather than one taking a name,
 *  because lib/chat.ts stores the COMPONENT and a lookup that can miss would
 *  put a blank square where the platform belongs. */
function glyph(title: string, parts: readonly Part[]) {
  const Glyph = (props: SVGProps<SVGSVGElement>) => (
    <svg
      viewBox="0 0 24 24"
      role="img"
      // Decorative BY DEFAULT and overridable: every caller in ChatPanel sits
      // beside the platform's name in text, so announcing the mark as well
      // reads the platform twice to a screen reader. The one caller that has
      // no adjacent label passes its own aria-label, which wins.
      aria-hidden="true"
      focusable="false"
      {...props}
      // After the spread, so no caller can turn the mark back into a tintable
      // shape: the parts carry their own fills.
      fill="none"
    >
      <title>{title}</title>
      {parts.map((p) => (
        <path key={p.d} d={p.d} fill={p.fill} />
      ))}
    </svg>
  );
  Glyph.displayName = `${title}Glyph`;
  return Glyph;
}

export const YouTubeGlyph = glyph("YouTube", [
  {
    d: "M23.498 6.186a3.016 3.016 0 0 0-2.122-2.136C19.505 3.545 12 3.545 12 3.545s-7.505 0-9.377.505A3.017 3.017 0 0 0 .502 6.186C0 8.07 0 12 0 12s0 3.93.502 5.814a3.016 3.016 0 0 0 2.122 2.136c1.871.505 9.376.505 9.376.505s7.505 0 9.377-.505a3.015 3.015 0 0 0 2.122-2.136C24 15.93 24 12 24 12s0-3.93-.502-5.814zM9.545 15.568V8.432L15.818 12l-6.273 3.568z",
    fill: YOUTUBE_RED,
  },
  { d: "M9.545 15.568V8.432L15.818 12l-6.273 3.568z", fill: WHITE },
]);

export const TwitchGlyph = glyph("Twitch", [
  {
    d: "M11.571 4.714h1.715v5.143H11.57zm4.715 0H18v5.143h-1.714zM6 0L1.714 4.286v15.428h5.143V24l4.286-4.286h3.428L22.286 12V0zm14.571 11.143l-3.428 3.428h-3.429l-3 3v-3H6.857V1.714h13.714Z",
    fill: MONO,
  },
]);

export const FacebookGlyph = glyph("Facebook", [
  // The white disc behind the blue: the "f" is the part of the circle the
  // Simple Icons path leaves open, and Meta's mark has it white, never
  // whatever happens to be behind it. Inset a hair so no white rims the blue.
  { d: "M12 .15a11.85 11.85 0 1 0 0 23.7a11.85 11.85 0 1 0 0-23.7Z", fill: WHITE },
  {
    d: "M9.101 23.691v-7.98H6.627v-3.667h2.474v-1.58c0-4.085 1.848-5.978 5.858-5.978.401 0 .955.042 1.468.103a8.68 8.68 0 0 1 1.141.195v3.325a8.623 8.623 0 0 0-.653-.036 26.805 26.805 0 0 0-.733-.009c-.707 0-1.259.096-1.675.309a1.686 1.686 0 0 0-.679.622c-.258.42-.374.995-.374 1.752v1.297h3.919l-.386 2.103-.287 1.564h-3.246v8.245C19.396 23.238 24 18.179 24 12.044c0-6.627-5.373-12-12-12s-12 5.373-12 12c0 5.628 3.874 10.35 9.101 11.647Z",
    fill: FACEBOOK_BLUE,
  },
]);

export const KickGlyph = glyph("Kick", [
  {
    d: "M1.333 0h8v5.333H12V2.667h2.667V0h8v8H20v2.667h-2.667v2.666H20V16h2.667v8h-8v-2.667H12v-2.666H9.333V24h-8Z",
    fill: MONO,
  },
]);

export const XGlyph = glyph("X", [
  {
    d: "M18.901 1.153h3.68l-8.04 9.19L24 22.846h-7.406l-5.8-7.584-6.638 7.584H.474l8.6-9.83L0 1.154h7.594l5.243 6.932ZM17.61 20.644h2.039L6.486 3.24H4.298Z",
    fill: MONO,
  },
]);
