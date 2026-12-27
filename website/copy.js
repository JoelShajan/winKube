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
