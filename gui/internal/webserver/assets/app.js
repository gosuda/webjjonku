// This page signs in with the token of its address, and then starts the control panel.
'use strict';

const texts = {
  en: {
    loading: 'The control panel starts…',
    signedOut: 'This page is signed out. Open the newest link that webjjonku-gui shows in its terminal. ' +
      'If the program does not run, start it again with: webjjonku-gui --web',
    graphics: 'This browser cannot draw the control panel, because it has no WebGL 2. ' +
      'Turn on graphics acceleration in its settings, or use another browser.',
    stopped: 'The control panel stopped. Load this page again.',
  },
  ko: {
    loading: '관리 화면을 여는 중입니다…',
    signedOut: '로그인이 끝났습니다. webjjonku-gui를 실행한 터미널에 나온 가장 새 링크를 여세요. ' +
      '프로그램이 꺼져 있으면 다시 실행하세요: webjjonku-gui --web',
    graphics: '이 브라우저에는 WebGL 2가 없어서 관리 화면을 그릴 수 없습니다. ' +
      '브라우저 설정에서 그래픽 가속을 켜거나 다른 브라우저를 쓰세요.',
    stopped: '관리 화면이 멈췄습니다. 이 페이지를 새로 고치세요.',
  },
}[navigator.language.startsWith('ko') ? 'ko' : 'en'];

const stored = 'webjjonku';
// say shows a message in place of the panel.
const say = (text) => {
  document.querySelector('canvas')?.remove();
  document.getElementById('message').textContent = text;
};

// The panel calls this when the server does not know the session anymore.
window.webjjonkuSignedOut = () => {
  sessionStorage.removeItem(stored);
  location.reload();
};

// signIn returns false if there is no session. A used link does not end the session of this tab.
const signIn = async () => {
  const token = new URLSearchParams(location.hash.slice(1)).get('t');
  if (token) {
    history.replaceState(null, '', '/');
    const answer = await fetch('api/session', {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ token }),
    });
    if (answer.ok) sessionStorage.setItem(stored, await answer.text());
  }
  return sessionStorage.getItem(stored) !== null;
};

// The panel asks for the keyboard with this variable, but its text input takes it only at the next key or
// mouse event. In a dialog that opens after an answer of the server, the first typed letter would be lost.
const takeKeyboard = () => {
  let wanted;
  Object.defineProperty(window, '_ggwd_textinput_y', {
    get: () => wanted,
    set: (y) => {
      wanted = y;
      if (y !== undefined) queueMicrotask(() => document.body.dispatchEvent(new Event('keyup')));
    },
  });
  // The search of the panel has the key that opens the search of many browsers.
  addEventListener('keydown', (key) => {
    if ((key.ctrlKey || key.metaKey) && key.code === 'KeyK') key.preventDefault();
  }, true);
};

const start = async () => {
  say(texts.loading);
  if (!await signIn()) return say(texts.signedOut);
  if (!document.createElement('canvas').getContext('webgl2')) return say(texts.graphics);
  takeKeyboard();
  const go = new Go();
  const { instance } = await WebAssembly.instantiateStreaming(fetch('main.wasm.gz'), go.importObject);
  await go.run(instance);
  say(texts.stopped);
};

// A new link that a person opens in this tab changes only the part after #.
addEventListener('hashchange', () => location.reload());
start().catch((problem) => {
  console.error(problem);
  say(texts.stopped);
});
