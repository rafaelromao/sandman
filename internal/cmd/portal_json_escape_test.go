package cmd

import "testing"

// portalJSONEscapeAssertJS checks rendered highlight HTML against the text it
// came from: once the generated json-* and term-* span wrappers are removed,
// no markup may remain, and decoding the entities the renderers emit must give
// back the original text. A number token inside a payload (the 1 in alert(1))
// therefore cannot hide a raw tag.
const portalJSONEscapeAssertJS = `
function assertEscapedRoundTrip(input, html, label) {
  const stripped = String(html).replace(/<span class="[a-z-]+">/g, '').replace(/<\/span>/g, '');
  if (/[<>]/.test(stripped)) throw new Error(label + ': raw markup reached the HTML: ' + html);
  const decoded = stripped
    .replace(/&lt;/g, '<').replace(/&gt;/g, '>')
    .replace(/&quot;/g, '"').replace(/&#39;/g, "'")
    .replace(/&amp;/g, '&');
  if (decoded !== input) throw new Error(label + ': rendered text changed: ' + JSON.stringify(decoded));
}
const markupLines = [
  '{"a": true} <img src=x onerror=alert(1)>',
  '[<script>alert("x")</script>]',
  '{"k": "v", <b title=\'t\'>&amp;</b>}',
];
`

func TestPortalLogFallbackRender_EscapesMarkupOutsideJSONTokens(t *testing.T) {
	js := portalJSONEscapeAssertJS + `
if (typeof Prism !== 'undefined' && Prism.tokenize) throw new Error('fallback path expected: Prism.tokenize must be absent');
for (const line of markupLines) {
  assertEscapedRoundTrip(line, SandmanPortalDiff.highlightTerminalLog(line), 'fallback render of ' + JSON.stringify(line));
}
console.log('PASS');
`
	runNodeScript(t, js)
}

// portalPrismHarnessSetupJS installs a minimal Prism before portal_diff.js
// loads, so highlightTerminalLog takes its Prism render path.
const portalPrismHarnessSetupJS = `sandbox.Prism = {
  languages: {},
  util: { encode: function(value) { return String(value); } },
  Token: { stringify: function(token) { return '<span class="token ' + token.type + '">' + token.content + '</span>'; } },
  tokenize: function(text, grammar) {
    return grammar['term-action'].pattern.test(text) ? [{ type: 'term-action', content: text }] : [text];
  }
};`

func TestPortalLogPrismRender_EscapesMarkupOutsideJSONTokens(t *testing.T) {
	js := portalJSONEscapeAssertJS + `
if (!sandbox.Prism.tokenize || !sandbox.Prism.languages['sandman-log']) throw new Error('Prism path expected: harness Prism must be installed');
for (const line of markupLines) {
  assertEscapedRoundTrip(line, SandmanPortalDiff.highlightTerminalLog(line), 'Prism render of ' + JSON.stringify(line));
}
console.log('PASS');
`
	runNodeScriptWithSetup(t, portalPrismHarnessSetupJS, js)
}

func TestPortalHighlightJSON_EscapesUntokenizedTextAndKeepsTokens(t *testing.T) {
	js := portalJSONEscapeAssertJS + `
for (const line of markupLines) {
  assertEscapedRoundTrip(line, SandmanPortalDiff.highlightJSON(line), 'highlightJSON of ' + JSON.stringify(line));
}
const document = '{\n  "type": "run.started",\n  "payload": {"ok": true, "count": -1.5e3, "none": null, "items": [1, "<two>"]}\n}';
const html = SandmanPortalDiff.highlightJSON(document);
assertEscapedRoundTrip(document, html, 'highlightJSON of an events document');
for (const want of ['<span class="json-key">&quot;type&quot;</span>', '<span class="json-string">&quot;run.started&quot;</span>',
  '<span class="json-boolean">true</span>', '<span class="json-number">-1.5e3</span>', '<span class="json-null">null</span>',
  '<span class="json-string">&quot;&lt;two&gt;&quot;</span>', '<span class="json-punctuation">{</span>']) {
  if (html.indexOf(want) === -1) throw new Error('expected token ' + want + ' in ' + html);
}
console.log('PASS');
`
	runNodeScript(t, js)
}
