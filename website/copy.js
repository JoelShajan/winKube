for (const block of document.querySelectorAll('pre')) {
  const command = block.querySelector('code');
  const panel = document.createElement('div');
  panel.className = 'panel';
  block.before(panel);
  const label = document.createElement('span');
  label.textContent = 'PowerShell';
  const button = document.createElement('button');
  button.type = 'button';
  button.textContent = 'Copy';
  button.setAttribute('aria-live', 'polite');
  panel.append(label, button, block);
  let timer;
  button.addEventListener('click', async () => {
    clearTimeout(timer);
    try {
      await navigator.clipboard.writeText(command.textContent);
      button.textContent = 'Copied';
    } catch {
      const selection = window.getSelection();
      selection.selectAllChildren(command);
      button.textContent = 'Press Ctrl+C';
    }
    timer = setTimeout(() => { button.textContent = 'Copy'; }, 2200);
  });
}

// Replay example output locally. The preview never connects to a visitor's lab.
const demo = document.querySelector('.window');
const views = demo.querySelectorAll('[aria-controls]');
for (const button of views) {
  button.addEventListener('click', () => {
    for (const choice of views) {
      const selected = choice === button;
      choice.setAttribute('aria-pressed', String(selected));
      document.getElementById(choice.getAttribute('aria-controls')).hidden = !selected;
    }
  });
}
const toggle = demo.querySelector('.toggle');
toggle.addEventListener('click', () => {
  const running = demo.dataset.running !== 'true';
  demo.dataset.running = String(running);
  demo.querySelector('.state').textContent = running ? 'API ready' : 'Stopped';
  toggle.textContent = running ? 'Stop lab' : 'Start lab';
});
