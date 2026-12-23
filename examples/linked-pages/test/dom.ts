// A page's DOM under Bun, so that the test opens the editor the browser does.
import { Window } from 'happy-dom';

const window = new Window({ url: 'https://wiki.example/' });
const target = globalThis as unknown as Record<string, unknown>;
target['window'] = window;
target['innerHeight'] = 800;
target['innerWidth'] = 1200;
target['requestAnimationFrame'] = (draw: () => void) => setTimeout(draw);
for (const name of ['document', 'navigator', 'Node', 'Element', 'HTMLElement', 'Text', 'Range', 'DOMParser', 'MutationObserver', 'Event', 'MouseEvent', 'KeyboardEvent', 'ClipboardEvent', 'getComputedStyle', 'getSelection']) {
  const value = (window as unknown as Record<string, unknown>)[name];
  target[name] = typeof value === 'function' && !/^[A-Z]/.test(name) ? value.bind(window) : value;
}
