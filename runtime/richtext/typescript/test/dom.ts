// A DOM for real editor views under bun. It lays nothing out, so what needs
// a caret's place on screen is in test/browser.
import { Window } from 'happy-dom';

const window = new Window({ url: 'https://app.example/' });
const target = globalThis as unknown as Record<string, unknown>;
target['window'] = window;
for (const name of ['document', 'navigator', 'Node', 'Element', 'HTMLElement', 'Text', 'Range', 'DOMParser', 'MutationObserver', 'Event', 'MouseEvent', 'KeyboardEvent', 'ClipboardEvent', 'getComputedStyle', 'getSelection']) {
  const value = (window as unknown as Record<string, unknown>)[name];
  target[name] = typeof value === 'function' && !/^[A-Z]/.test(name) ? value.bind(window) : value;
}
target['innerHeight'] = 800;
target['innerWidth'] = 1200;
