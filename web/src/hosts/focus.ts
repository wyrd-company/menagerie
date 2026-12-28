export function moveFocusFrom(trigger: HTMLElement, next: HTMLElement | null) {
  if (document.activeElement === trigger || document.activeElement === document.body) next?.focus();
}
